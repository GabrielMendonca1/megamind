// Static checks of contract/schema: no server needed.

import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { SchemaRegistry } from "./validator";

const root = join(import.meta.dir, "..");
const registry = new SchemaRegistry(join(root, "schema"));
const catalog = JSON.parse(readFileSync(join(root, "mcp-tools.json"), "utf8"));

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

  test("the catalog: flat strict schemas, typed props, short descriptions, full annotations", () => {
    const names = catalog.tools.map((t: any) => t.name);
    expect(new Set(names).size).toBe(names.length);
    // The budget is per tools/list. Only mm offers read_channels; only the hub offers file upload.
    expect(catalog.tools.find((t: any) => t.name === "read_channels").serves).toEqual(["local"]);
    const mm = catalog.tools.filter((t: any) => t.feature !== "attach");
    const hub = catalog.tools.filter((t: any) => t.serves.includes("company"));
    expect(mm.length).toBeLessThanOrEqual(25);
    expect(hub.length).toBeLessThanOrEqual(25);
    for (const t of catalog.tools) {
      expect(t.description.length).toBeLessThan(250);
      expect(["read", "write"]).toContain(t.group);
      expect(t.annotations.readOnlyHint).toBe(t.group === "read");
      for (const k of ["readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"]) expect(typeof t.annotations[k]).toBe("boolean");
      expect(t.inputSchema.type).toBe("object");
      expect(t.inputSchema.additionalProperties).toBe(false);
      expect(t.inputSchema.anyOf ?? t.inputSchema.oneOf).toBeUndefined();
      for (const [name, prop] of Object.entries<any>(t.inputSchema.properties)) {
        expect(typeof prop.type).toBe("string");
        expect(name).not.toMatch(/session_id|secret|token/);
      }
      for (const r of t.inputSchema.required) expect(Object.keys(t.inputSchema.properties)).toContain(r);
    }
    expect(catalog.tools.filter((t: any) => t.annotations.destructiveHint).map((t: any) => t.name)).toEqual(["stop_session"]);
    expect(JSON.stringify(catalog.tools.map(({ name, description, inputSchema, annotations }: any) => ({ name, description, inputSchema, annotations }))).length / 4).toBeLessThan(6000);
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
