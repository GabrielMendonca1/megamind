// Minimal JSON Schema (2020-12 subset) validator with no dependencies.
//
// The contract must run offline, so this file implements only the keywords the
// schemas in ../schema use. Any other keyword is a schema error, not silently
// ignored: a schema cannot claim a rule this validator does not enforce.

import { readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";

export type Schema = boolean | { [key: string]: unknown };

const ANNOTATIONS = new Set(["$schema", "$id", "$comment", "$defs", "title", "description", "examples", "deprecated", "x-removal"]);
const KEYWORDS = new Set([
  "$ref", "type", "enum", "const", "properties", "required", "additionalProperties", "items", "contains",
  "minItems", "maxItems", "uniqueItems", "minLength", "maxLength", "pattern", "minimum", "maximum",
  "anyOf", "oneOf", "allOf", "not", "format",
]);
const FORMATS: Record<string, RegExp> = {
  "date-time": /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/,
  date: /^\d{4}-\d{2}-\d{2}$/,
};

export class SchemaRegistry {
  private docs = new Map<string, Schema>();
  constructor(readonly root: string) {
    for (const file of walk(root)) this.docs.set(resolve(file), JSON.parse(readFileSync(file, "utf8")));
  }
  files(): string[] {
    return [...this.docs.keys()];
  }
  path(name: string): string {
    return resolve(this.root, name);
  }
  get(name: string): Schema {
    const doc = this.docs.get(this.path(name));
    if (doc === undefined) throw new Error(`unknown schema ${name}`);
    return doc;
  }
  // Resolves "file#/json/pointer" relative to the file that holds the $ref.
  resolveRef(base: string, ref: string): { file: string; schema: Schema } {
    const [path, pointer = ""] = ref.split("#");
    const file = path ? resolve(dirname(base), path) : base;
    let node: unknown = this.docs.get(file);
    if (node === undefined) throw new Error(`unresolved $ref ${ref} from ${relative(this.root, base)}`);
    for (const part of pointer.split("/").filter(Boolean)) {
      node = (node as Record<string, unknown>)[part.replace(/~1/g, "/").replace(/~0/g, "~")];
      if (node === undefined) throw new Error(`unresolved $ref ${ref} from ${relative(this.root, base)}`);
    }
    return { file, schema: node as Schema };
  }

  // Structural check of every schema: known keywords, resolvable refs, compilable patterns.
  lint(): string[] {
    const problems: string[] = [];
    for (const [file, doc] of this.docs) this.lintNode(file, doc, "#", problems);
    return problems;
  }
  private lintNode(file: string, node: unknown, at: string, problems: string[]) {
    if (typeof node === "boolean") return;
    if (!node || typeof node !== "object" || Array.isArray(node)) {
      problems.push(`${relative(this.root, file)}${at}: schema must be an object or boolean`);
      return;
    }
    const s = node as Record<string, unknown>;
    for (const key of Object.keys(s)) {
      if (!KEYWORDS.has(key) && !ANNOTATIONS.has(key)) problems.push(`${relative(this.root, file)}${at}: unsupported keyword ${key}`);
    }
    if (typeof s.$ref === "string") {
      try {
        this.resolveRef(file, s.$ref);
      } catch (error) {
        problems.push(String((error as Error).message));
      }
    }
    if (typeof s.pattern === "string") {
      try {
        new RegExp(s.pattern, "u");
      } catch {
        problems.push(`${relative(this.root, file)}${at}: invalid pattern`);
      }
    }
    if (typeof s.format === "string" && !FORMATS[s.format]) problems.push(`${relative(this.root, file)}${at}: unknown format ${s.format}`);
    for (const key of ["properties", "$defs"]) {
      for (const [name, child] of Object.entries((s[key] as Record<string, unknown>) ?? {})) this.lintNode(file, child, `${at}/${key}/${name}`, problems);
    }
    for (const key of ["items", "additionalProperties", "not", "contains"]) {
      if (s[key] !== undefined && typeof s[key] !== "boolean") this.lintNode(file, s[key], `${at}/${key}`, problems);
    }
    for (const key of ["anyOf", "oneOf", "allOf"]) {
      ((s[key] as unknown[]) ?? []).forEach((child, i) => this.lintNode(file, child, `${at}/${key}/${i}`, problems));
    }
  }

  // Validates against a definition of one file, e.g. ("http.schema.json", "rotateResult").
  validateRef(name: string, def: string, value: unknown): string[] {
    const errors: string[] = [];
    const target = this.resolveRef(this.path(name), `#/$defs/${def}`);
    this.check(target.file, target.schema, value, "$", errors);
    return errors;
  }

  // The single JSON type a schema location admits, following $ref and
  // anyOf/oneOf branches that agree; undefined when it is not a single type.
  typeOf(name: string, pointer: string): string | undefined {
    const start = this.resolveRef(this.path(name), pointer);
    const visit = (file: string, schema: Schema): string | undefined => {
      if (typeof schema === "boolean") return undefined;
      if (typeof schema.type === "string") return schema.type;
      if (typeof schema.$ref === "string") {
        const target = this.resolveRef(file, schema.$ref);
        return visit(target.file, target.schema);
      }
      const branches = (schema.anyOf ?? schema.oneOf) as Schema[] | undefined;
      if (!branches) return undefined;
      const types = new Set(branches.map((b) => visit(file, b)));
      return types.size === 1 ? [...types][0] : undefined;
    };
    return visit(start.file, start.schema);
  }

  validate(name: string, value: unknown): string[] {
    const errors: string[] = [];
    const file = this.path(name);
    this.check(file, this.get(name), value, "$", errors);
    return errors;
  }

  private check(file: string, schema: Schema, value: unknown, at: string, errors: string[]): void {
    if (schema === true) return;
    if (schema === false) {
      errors.push(`${at}: not allowed`);
      return;
    }
    const s = schema;
    if (typeof s.$ref === "string") {
      const target = this.resolveRef(file, s.$ref);
      this.check(target.file, target.schema, value, at, errors);
    }
    if (s.type !== undefined) {
      const types = Array.isArray(s.type) ? s.type : [s.type];
      if (!types.some((t) => typeOf(value, t as string))) {
        errors.push(`${at}: expected ${types.join("|")}, got ${JSON.stringify(value)?.slice(0, 80)}`);
        return;
      }
    }
    if (s.const !== undefined && !deepEqual(s.const, value)) errors.push(`${at}: expected const ${JSON.stringify(s.const)}`);
    if (Array.isArray(s.enum) && !s.enum.some((v) => deepEqual(v, value))) errors.push(`${at}: ${JSON.stringify(value)} not in ${JSON.stringify(s.enum)}`);
    if (typeof value === "string") {
      const length = [...value].length;
      if (typeof s.minLength === "number" && length < s.minLength) errors.push(`${at}: shorter than ${s.minLength}`);
      if (typeof s.maxLength === "number" && length > s.maxLength) errors.push(`${at}: longer than ${s.maxLength}`);
      if (typeof s.pattern === "string" && !new RegExp(s.pattern, "u").test(value)) errors.push(`${at}: ${JSON.stringify(value)} does not match ${s.pattern}`);
      if (typeof s.format === "string" && !FORMATS[s.format].test(value)) errors.push(`${at}: ${JSON.stringify(value)} is not ${s.format}`);
    }
    if (typeof value === "number") {
      if (typeof s.minimum === "number" && value < s.minimum) errors.push(`${at}: below ${s.minimum}`);
      if (typeof s.maximum === "number" && value > s.maximum) errors.push(`${at}: above ${s.maximum}`);
    }
    if (Array.isArray(value)) {
      if (typeof s.minItems === "number" && value.length < s.minItems) errors.push(`${at}: fewer than ${s.minItems} items`);
      if (typeof s.maxItems === "number" && value.length > s.maxItems) errors.push(`${at}: more than ${s.maxItems} items`);
      if (s.uniqueItems === true && new Set(value.map((v) => JSON.stringify(v))).size !== value.length) errors.push(`${at}: duplicated items`);
      if (s.contains !== undefined && !value.some((v) => this.matches(file, s.contains as Schema, v))) errors.push(`${at}: no item matches contains`);
      if (s.items !== undefined) value.forEach((v, i) => this.check(file, s.items as Schema, v, `${at}[${i}]`, errors));
    }
    if (value && typeof value === "object" && !Array.isArray(value)) {
      const object = value as Record<string, unknown>;
      for (const key of (s.required as string[]) ?? []) if (!(key in object)) errors.push(`${at}: missing ${key}`);
      const properties = (s.properties as Record<string, Schema>) ?? {};
      for (const [key, v] of Object.entries(object)) {
        if (key in properties) this.check(file, properties[key], v, `${at}.${key}`, errors);
        else if (s.additionalProperties !== undefined) this.check(file, s.additionalProperties as Schema, v, `${at}.${key}`, errors);
      }
    }
    for (const sub of (s.allOf as Schema[]) ?? []) this.check(file, sub, value, at, errors);
    if (Array.isArray(s.anyOf) && !s.anyOf.some((sub) => this.matches(file, sub as Schema, value))) {
      errors.push(`${at}: matches no anyOf branch (${this.firstBranchErrors(file, s.anyOf as Schema[], value, at)})`);
    }
    if (Array.isArray(s.oneOf)) {
      const count = s.oneOf.filter((sub) => this.matches(file, sub as Schema, value)).length;
      if (count !== 1) errors.push(`${at}: matches ${count} oneOf branches (${this.firstBranchErrors(file, s.oneOf as Schema[], value, at)})`);
    }
    if (s.not !== undefined && this.matches(file, s.not as Schema, value)) errors.push(`${at}: matches a forbidden schema`);
  }
  private matches(file: string, schema: Schema, value: unknown): boolean {
    const errors: string[] = [];
    this.check(file, schema, value, "$", errors);
    return errors.length === 0;
  }
  private firstBranchErrors(file: string, branches: Schema[], value: unknown, at: string): string {
    return branches
      .map((sub) => {
        const errors: string[] = [];
        this.check(file, sub, value, at, errors);
        return errors[0] ?? "ok";
      })
      .join(" / ");
  }
}

function typeOf(value: unknown, type: string): boolean {
  switch (type) {
    case "null": return value === null;
    case "boolean": return typeof value === "boolean";
    case "string": return typeof value === "string";
    case "number": return typeof value === "number" && Number.isFinite(value);
    case "integer": return typeof value === "number" && Number.isInteger(value);
    case "array": return Array.isArray(value);
    case "object": return value !== null && typeof value === "object" && !Array.isArray(value);
  }
  throw new Error(`unknown type ${type}`);
}

function deepEqual(a: unknown, b: unknown): boolean {
  return JSON.stringify(a) === JSON.stringify(b);
}

function walk(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    if (statSync(path).isDirectory()) return walk(path);
    return path.endsWith(".json") ? [path] : [];
  });
}
