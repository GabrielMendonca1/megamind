export class WireError extends Error {
  constructor(readonly action: string, readonly code: string | number) {
    super(`${action}: ${code}`);
  }
}

export class Device {
  constructor(readonly base: string, readonly tenant: string, readonly bearer: string, readonly headers: Record<string, string> = {}) {}
  get endpoint() { return `${this.base}/api/${this.tenant}/mcp`; }
  async rpc(method: string, params?: unknown) {
    const r = await fetch(this.endpoint, {
      method: 'POST', signal: AbortSignal.timeout(8_000), redirect: 'error',
      headers: { Authorization: `Bearer ${this.bearer}`, 'X-Forwarded-Proto': 'https', 'Content-Type': 'application/json', ...this.headers },
      body: JSON.stringify({ jsonrpc: '2.0', id: crypto.randomUUID(), method, params }),
    });
    if (!r.ok) throw new WireError(method, r.status);
    const json = await r.json();
    if (json.error || !json.result) throw new WireError(method, json.error?.code ?? 'missing result');
    return json.result;
  }
  async tool(name: string, args: object = {}) {
    const result = await this.rpc('tools/call', { name, arguments: args });
    const value = JSON.parse(result.content[0].text);
    if (result.isError) throw new WireError(name, value.error?.code ?? value.code ?? 'tool error');
    return value;
  }
  async features(): Promise<string[]> {
    const init = await this.rpc('initialize');
    return init.capabilities?.[this.tenant]?.features ?? [];
  }
}
