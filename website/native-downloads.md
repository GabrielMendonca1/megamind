# Publicação de instaladores com interface

O site central pode oferecer um instalador independente do feed de atualização do Desktop. Nada é habilitado só por colocar um arquivo no servidor. Não há upload via HTTP. Os pins são os argumentos `-mac-installer` e `-windows-installer` de `website/`, vazios por padrão. Sem pacote elegível, `/baixar` informa a indisponibilidade da interface e distingue as alternativas técnicas.

## Aprovação e entrega (por plataforma)

1. Use `installer/` para montar o pacote de produção para **a origem exata** do site de destino, com os três assistentes da mesma versão do `website/`. Não inclua contas, chaves, códigos de convite ou cookies. Prepare os assistentes de uma nova versão com uma instância isolada que reproduza a origem e os arquivos da release. Não copie os de um site de homologação com outra origem.
2. Verifique a identidade do editor esperado, a assinatura nativa do pacote e a correspondência dos assistentes embutidos com os arquivos aprovados **antes** de confiar nos hashes. No Mac, verificar também notarização e staple. No Windows, verificar Authenticode e carimbo de tempo. Teste a instalação a partir do navegador no sistema operacional real. Um hash ou um campo `signing` no JSON não substitui essas etapas. O programa não valida uma cadeia de assinatura do macOS/Windows.
3. Pela saída verificada do build, obtenha `P = SHA-256 do pacote` e `M = SHA-256 dos bytes exatos de manifest.json`, ambos hexadecimais minúsculos. O valor do pin da plataforma é `P:M` (não derive os valores de uma cópia não confiável no servidor). O programa precisa das duas âncoras para não aceitar a troca apenas dos metadados.
4. Disponibilize o pacote e `manifest.json` como diretório imutável e somente leitura em `setup/<P>/` na pasta de `-app`. Não use a pasta pública `app/<versão>/`. Nomes de pacote: `Megamind-Instalador-<X.Y.Z>-macos-arm64.dmg` e `Megamind-Instalador-<X.Y.Z>-windows-x64.exe`. Passe os pins ao publicar o site, após autorização operacional. Não edite arquivos já publicados no lugar.
5. Ao publicar, o programa confere os dois hashes e compara cada assistente com o que ele mesmo gera, e só então copia o pacote para `/baixar/instalador/<P>/<arquivo>`. Um pacote que não confere fica de fora, com uma linha no log, e nenhuma página o oferece. Mudar a versão do Desktop ou um script pode exigir novo empacotamento. A página em celular permite ir à conta e aceitar convites sem baixar arquivos.

## Verificação e reversão

- Testes sem rede: `go test -run 'Test(NativeInstallers|DownloadPage|SetupScripts)' .` em `website/`. Os pacotes são fictícios; não substituem a validação de assinatura ou do sistema operacional.
- Antes da ativação: verificar os dois canais, a versão do `mm`, releases de Agent e Desktop, estados de migração, retomada e cliente existente. Validar que a página não depende de login e que nem o arquivo nem o URL contêm dados do usuário.
- Após ativação autorizada: conferir link, GET com verificação de hash, HEAD e retomada parcial. Não contar esses pedidos como instalações nem como dispositivos ativos.
- Reversão: voltar ao par de pins e aos assistentes/feed compatíveis da versão verificada anterior, ou retirar o pin de uma plataforma e deixar o fluxo técnico explícito. Nunca renomear um pacote de desenvolvimento para produção.
