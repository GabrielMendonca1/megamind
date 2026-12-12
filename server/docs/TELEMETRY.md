# Telemetria do app (Prometheus)

`POST /api/omni/telemetry`, `Authorization: Bearer <credencial de dispositivo>` (a mesma do `/api/omni/mcp`). Sem credencial válida: 401 `{"error":"unauthorized"}`.

Corpo JSON, máx. 64 KiB (413 acima): `{"common": {app_version, platform, arch, os_version, channel, install_id, session_id}, "events": [{"name", "ts" (RFC3339), "event_id" (opcional, string ≤64), "props": {chave: string|number|boolean|null}}]}`. De 1 a 50 eventos; fora disso ou JSON inválido: 400 `{"error":"invalid"}`.

`name` fora da allowlist (`app_opened`, `agent_started`, `agent_prompt_sent`, `agent_error`, `agent_hook_install_failed`, `daemon_start_failed`, `main_thread_hang_detected`, `runtime_rpc_start_failed`, `workspace_created`, `workspace_create_failed`, `repo_added`), `ts` inválido ou zero, `event_id` com mais de 64 caracteres, ou `props` que serializadas passem de 64 KiB: o evento é descartado (`dropped`), antes de gravar. Chaves, valores e campos de `common` são truncados a 200 caracteres. `props`: valores aninhados descartados, no máximo 20 chaves (as 20 primeiras em ordem alfabética), strings truncadas a 200 caracteres.

Resposta: 202 `{"accepted": n, "dropped": m}`. O lote válido é gravado numa transação (tudo ou nada); falha de banco: 503 `{"error":"unavailable"}` (nada gravado, o app pode reenviar). Idempotência: com `event_id`, índice único `(device, event_id)` (quando não vazio); evento já gravado conta como `accepted` sem duplicar. Limite de 120 requisições/hora por dispositivo (janela em memória): 429 `{"error":"rate_limited"}`.

Armazenamento: coleção `omni_app_telemetry_events` (migração `internal/migrations/omni_telemetry.go`, roda no boot), sem regras de API (só superuser). Retenção de 180 dias: cron `omni-telemetry-retention` (diário, 03:17). O `initialize` do MCP anuncia `capabilities.omni.telemetry: true`.
