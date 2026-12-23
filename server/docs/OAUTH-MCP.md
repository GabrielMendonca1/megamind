# Conector MCP de uma empresa só

Para um agente pessoal que alcança todas as empresas da pessoa, use o endereço do servidor, `https://<servidor>/mcp` ([one-server.md](../../docs/one-server.md#personal-agents)). Este aqui é o endereço de uma empresa.

1. No Claude, abra **Configurações → Conectores → Adicionar conector personalizado**. Use `https://<servidor>/api/<empresa>/mcp` como URL. Não informe ID ou segredo de cliente: o registro é dinâmico e o cliente é público.
2. Clique em **Conectar**. A página de consentimento usa a sua conta do servidor; se preciso, ela pede para entrar e volta. Autorize, e o servidor retorna ao Claude.
3. Para revogar, abra **Computadores e conectores** na página da empresa e revogue **OAuth connector: … (não verificado)**. Isso também invalida o refresh token. Os computadores continuam funcionando.

## Configuração

- O endereço anunciado é `MEGAMIND_URL`; o servidor não usa o `Host` da requisição.
- `MEGAMIND_OAUTH_REDIRECT_ALLOWLIST` (ou `<EMPRESA>_OAUTH_REDIRECT_ALLOWLIST`): lista separada por vírgulas que **substitui** a lista padrão. O padrão é `https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback`. Para habilitar loopback, acrescente explicitamente `http://localhost:*` ou `http://127.0.0.1:*`. Esses padrões exigem uma porta explícita e aceitam qualquer caminho; a URI usada no consentimento e no token ainda deve coincidir exatamente com a registrada.

O código de autorização dura 60 segundos, é de uso único e requer PKCE S256. O access token dura até 1 hora. Clientes que registram o grant `refresh_token` podem renová-lo por até 90 dias após o consentimento; com a concessão `owner` viva (o agente da pessoa), cada renovação estende esse prazo por mais 90 dias, então a conexão dura até a pessoa desconectar. Cada renovação invalida o access token anterior. Reutilizar um refresh token já rotacionado revoga o conector inteiro.

Descoberta, por empresa: `/.well-known/oauth-protected-resource/api/<empresa>/mcp` e `/.well-known/oauth-authorization-server/api/<empresa>`. Os demais endpoints são `/api/<empresa>/oauth/register`, `/oauth/authorize` e `/oauth/token`.

Tokens OAuth só autenticam `POST /api/<empresa>/mcp`; não autorizam SSH, rotação de aparelhos ou eventos. O registro dinâmico mantém até 200 clientes pendentes: eles expiram em 1 hora, e um registro novo substitui o pendente mais antigo se a fila estiver cheia. Clientes com concessão ativa ficam fora desse limite. Clientes que já tiveram concessão são removidos após 24 horas sem uso e sem concessão ativa.
