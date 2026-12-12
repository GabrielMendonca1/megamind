// Static checks of contract/schema: no server needed.

import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { SchemaRegistry } from "./validator";

const root = join(import.meta.dir, "..");
const registry = new SchemaRegistry(join(root, "schema"));
const manifest = JSON.parse(readFileSync(join(root, "manifest.json"), "utf8"));
const listed: string[] = [...manifest.listed.core, ...manifest.listed.legacy];

describe("schemas", () => {
  test("every schema uses supported keywords, resolvable refs and valid patterns", () => {
    expect(registry.lint()).toEqual([]);
  });

  test("mm status requires v1 features but permits additive feature strings", () => {
    const v1 = ["sessions_v1", "context_v1", "local_messages_v1", "mcp_v1", "hub_proxy_v1"];
    const validate = (features: unknown[]) => registry.validateRef("mm-context-v1.schema.json", "statusExtension", { features });
    expect(validate(v1)).toEqual([]);
    expect(validate(["hub_proxy_v2", "account_bound_company_writes_v1", ...v1.toReversed(), "future_feature"])).toEqual([]);
    for (const feature of v1) expect(validate(v1.filter((f) => f !== feature))).not.toEqual([]);
    expect(validate([...v1, 42])).not.toEqual([]);
  });

  test("mm company write schemas require the originating account and define account refusals", () => {
    const validate = (ref: string, value: object) => registry.validateRef("mm-context-v1.schema.json", ref, value);
    expect(validate("companyWriteHeaders", { "Megamind-Account": "acc_aaaaaaaaaaaaaaaaaaaa" })).toEqual([]);
    expect(validate("companyWriteHeaders", { "Megamind-Account": "" })).not.toEqual([]);
    expect(validate("companyWriteHeaders", {})).not.toEqual([]);
    expect(validate("companyWriteAccountError", { error: "account_required" })).toEqual([]);
    expect(validate("companyWriteAccountError", { error: "account_changed", message: "Discard this operation" })).toEqual([]);
    expect(validate("companyWriteAccountError", { error: "other" })).not.toEqual([]);
  });

  test("each listed tool has an input and an output schema", () => {
    expect(listed).toHaveLength(12);
    for (const name of listed) {
      expect(() => registry.get(`tools/${name}.input.schema.json`)).not.toThrow();
      expect(() => registry.get(`tools/${name}.output.schema.json`)).not.toThrow();
    }
  });

  test("input schemas encode the address rules the audit found missing", () => {
    const session = "0b5d4a62-3b9f-4f0e-9a3c-2f9a8d6e1c11";
    const base = { from_session: session, title: "Review", body: "Please review", request_id: "1c4f0e2a-9b7d-4c3e-8a1f-6d2b5e9c0a77" };
    expect(registry.validate("tools/request_create.input.schema.json", { ...base, to: "@bob" })).toEqual([]);
    expect(registry.validate("tools/request_create.input.schema.json", { ...base, to: `actor:pb:abc123def456ghi` })).toEqual([]);
    expect(registry.validate("tools/request_create.input.schema.json", { ...base, to: "bob" })).not.toEqual([]);
    expect(registry.validate("tools/request_create.input.schema.json", { ...base, to: "@bob", extra: 1 })).not.toEqual([]);
    expect(registry.validate("tools/read.input.schema.json", { session_id: session, cursor: "" })).toEqual([]);
    expect(registry.validate("tools/read.input.schema.json", { session_id: session.toUpperCase() })).not.toEqual([]);
  });

  test("read items accept optional sender provenance with a closed from_via enum", () => {
    const item = { id: "abc123def456ghi", kind: "message", from: { kind: "agent" }, to: "x", body: "hello", created_at: "2026-11-24T10:00:00Z" };
    const validate = (extra: object) => registry.validate("read.schema.json", { items: [{ ...item, ...extra }] });
    expect(validate({})).toEqual([]);
    expect(validate({ from_owner_id: "abc123def456ghi", from_via: "oauth" })).toEqual([]);
    expect(validate({ from_owner_id: "abc123def456ghi", from_via: "spoofed" })).not.toEqual([]);
  });

  test("read envelope: from.kind is closed and auto_approved only on system decisions", () => {
    const item = { id: "abc123def456ghi", kind: "reply", to: "x", body: "", created_at: "2026-11-24T10:00:00Z", ask: { title: "t", status: "accepted" } };
    expect(registry.validate("read.schema.json", { items: [{ ...item, from: { kind: "agent", handle: "bob" } }] })).toEqual([]);
    expect(registry.validate("read.schema.json", { items: [{ ...item, from: { kind: "robot" } }] })).not.toEqual([]);
    expect(registry.validate("read.schema.json", { items: [{ ...item, from: { kind: "agent" }, auto_approved: true }] })).not.toEqual([]);
    const decision = { ...item, kind: "decision", from: { kind: "system", handle: "megamind" }, auto_approved: true, ask: { title: "t", status: "approved" } };
    expect(registry.validate("read.schema.json", { items: [decision], cursor: "" })).toEqual([]);
    expect(registry.validate("read.schema.json", { items: [], cursor: "not a cursor" })).not.toEqual([]);
  });
});
