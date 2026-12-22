# Publicação de instaladores com interface

O site central pode oferecer um instalador independente do feed de atualização do Desktop. Nada é habilitado só por colocar um arquivo no servidor. Não há upload via HTTP. `CONTROL_SETUP_MAC_PIN` e `CONTROL_SETUP_WINDOWS_PIN` ficam vazios por padrão. Sem pacote elegível, `/baixar` informa a indisponibilidade da interface e distingue as alternativas técnicas.

## Aprovação e entrega (por plataforma)

1. Use `installer/` para montar o pacote de produção para **a origem exata** do site de destino, com os três assistentes da mesma versão do `control`. Não inclua contas, chaves, códigos de convite ou cookies. Prepare os assistentes de uma nova versão com uma instância isolada que reproduza a origem e os arquivos da release. Não copie os de um site de homologação com outra origem.
2. Verifique a identidade do editor esperado, a assinatura nativa do pacote e a correspondência dos assistentes embutidos com os arquivos aprovados **antes** de confiar nos hashes. No Mac, verificar também notarização e staple. No Windows, verificar Authenticode e carimbo de tempo. Teste a instalação a partir do navegador no sistema operacional real. Um hash ou um campo `signing` no JSON não substitui essas etapas. O serviço Linux não valida uma cadeia de assinatura do macOS/Windows.
3. Pela saída verificada do build, obtenha `P = SHA-256 do pacote` e `M = SHA-256 dos bytes exatos de manifest.json`, ambos hexadecimais minúsculos. O valor da variável de configuração da plataforma é `P:M` (não derive os valores de uma cópia não confiável no servidor). O `control` precisa das duas âncoras para não aceitar a troca apenas dos metadados.
4. Disponibilize o pacote e `manifest.json` como diretório imutável e somente leitura em `$APP_RELEASES_DIR/setup/<P>/`. Não use a pasta pública `app/<versão>/`. Nomes de pacote: `Megamind-Instalador-<X.Y.Z>-macos-arm64.dmg` e `Megamind-Instalador-<X.Y.Z>-windows-x64.exe`. Configure os pins na ativação da versão do serviço, após autorização operacional. Não edite arquivos já publicados no lugar.
5. O serviço confere os dois hashes ao montar as rotas, registra apenas o caminho exato `/baixar/instalador/<P>/<arquivo>` e não expõe o diretório. Na página e no download, revalida o arquivo imutável e compara o hash de cada assistente com o conteúdo que o site gera atualmente. Uma mudança de versão ou de script pode ocultar a oferta e exigir novo empacotamento. GET e HEAD de uma oferta removida não devem continuar entregando o pacote. A página em celular permite ir à conta e aceitar convites sem baixar nem transferir arquivos.

## Verificação e reversão

- Testes sem rede: `go test -run 'Test(NativeSetupPublication|MobileDownloadPage|Download)' .` em `control/`. Os pacotes são fictícios; não substituem a validação de assinatura ou do sistema operacional.
- Antes da ativação: verificar os dois canais, a versão do `mm`, releases de Agent e Desktop, estados de migração, retomada e cliente existente. Validar que a página não depende de login e que nem o arquivo nem o URL contêm dados do usuário.
- Após ativação autorizada: conferir link, GET com verificação de hash, HEAD e retomada parcial. Não contar esses pedidos como instalações nem como dispositivos ativos.
- Reversão: voltar ao par de pins e aos assistentes/feed compatíveis da versão verificada anterior, ou retirar o pin de uma plataforma e deixar o fluxo técnico explícito. Nunca renomear um pacote de desenvolvimento para produção.
