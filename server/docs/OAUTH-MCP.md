# Conector MCP remoto no Claude

1. No Claude, abra **Configurações → Conectores → Adicionar conector personalizado**. Use `https://mainframe.ogtecnologia.com.br/api/omni/mcp` como URL do servidor. Não informe ID ou segredo de cliente: o registro é dinâmico e o cliente é público.
2. Clique em **Conectar**. A página de consentimento usa o login normal do hub (inclusive código de e-mail, se habilitado). Se necessário, abra **Entrar no hub**, faça login na outra aba e volte para verificar a conta e autorizar. O hub então retorna ao Claude.
3. Para revogar o acesso, localize **OAuth connector: … (não verificado)** em **Aparelhos** no hub e revogue-o. Isso também invalida o refresh token. Os bearers de aparelhos já matriculados continuam funcionando.

## Configuração do hub

- `OMNI_PUBLIC_URL=https://mainframe.ogtecnologia.com.br`: fixa o endereço público anunciado pelo hub. Sem uma URL pública válida, OAuth fica desabilitado; o hub não usa o `Host` da requisição. O Compose já define a URL de produção. Um caminho opcional identifica o issuer; o MCP e os endpoints OAuth ficam na origem, sob `/api/omni`.
- `OMNI_OAUTH_REDIRECT_ALLOWLIST`: lista separada por vírgulas que **substitui** a lista padrão. O padrão é `https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback`. Para habilitar loopback, acrescente explicitamente `http://localhost:*` ou `http://127.0.0.1:*` à lista configurada. Esses padrões exigem uma porta explícita e aceitam qualquer caminho; a URI usada no consentimento e no token ainda deve coincidir exatamente com a registrada.

O código de autorização dura 60 segundos, é de uso único e requer PKCE S256. O access token dura até 1 hora. Clientes que registram o grant `refresh_token` podem renová-lo por até 90 dias após o consentimento; com a concessão `owner` viva (o Duet, via broker), cada renovação estende esse prazo por mais 90 dias, então a conexão dura até a pessoa desconectar. Cada renovação invalida o access token anterior. Reutilizar um refresh token já rotacionado revoga o conector inteiro.

Descoberta: `/.well-known/oauth-protected-resource` (também em `/.well-known/oauth-protected-resource/api/omni/mcp`) e `/.well-known/oauth-authorization-server` (também com o caminho do issuer, quando configurado). Os demais endpoints são `/api/omni/oauth/register`, `/api/omni/oauth/authorize` e `/api/omni/oauth/token`.

Tokens OAuth só autenticam `POST /api/omni/mcp`; não autorizam SSH, rotação de aparelhos ou eventos. O registro dinâmico mantém até 200 clientes pendentes: eles expiram em 1 hora, e um registro novo substitui o pendente mais antigo se a fila estiver cheia. Clientes com concessão ativa ficam fora desse limite. Clientes que já tiveram concessão são removidos após 24 horas sem uso e sem concessão ativa.
