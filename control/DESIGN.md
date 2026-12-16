# Megamind · web

## Brief

Quem desenvolve sozinho quer instalar. Quem trabalha em equipe quer entrar com o e-mail certo, confirmar o acesso e começar a colaborar. O caso difícil é um convite aceito que o hub ainda não confirmou. O estado e a próxima ação devem existir em texto, independentemente da arte. Português brasileiro, inclusive no celular. Usar os templates do Go, CSS e ilustrações locais. Sem scripts no cliente, sem CDN, sem rastreamento. Não confundir autorização da conta com presença.

## Três caminhos

Notas de 1 a 5: originalidade / adequação / viabilidade / portabilidade (menor é melhor nesta última).

* **Retrato coletivo** (identidade, 5/5/5/1). A Fila representa três perfis simultâneos. Cada ação traz outra composição Spectrum para o mesmo lugar, como tintas que se alinham. Grotesca próxima de uma pequena vinheta quente. Reconhecimento. Foto: o diretório ao lado de Persistence, trocando para Between ao abrir um convite.
* **Passagem do bastão** (processo, 4/4/4/3). Uma coluna de mensagens como a delegação entre pessoa, agente e colega. Ao abrir uma etapa, seu marcador passa à próxima linha. Mono com preto e prata. Continuidade. Foto: a passagem do convite à confirmação. Forçaria sequência onde os caminhos são independentes.
* **Pauta de três vozes** (regra formal, 4/3/4/2). As relações pessoa/pessoa, pessoa/agente e agente/agente dividem a tela em três colunas, uma tinta por voz. Ao escolher uma, o texto em grotesca larga ocupa as três. Energia. Foto: três títulos virando um. Custa espaço demais no telefone.

Escolha: o retrato acompanha uma ação real sem mudar o significado ou a ordem dos controles.

## Cartão de conceito

- Ideia: o Megamind muda de retrato conforme você trabalha com outras pessoas e agentes.
- Metáfora: a mesma matriz de impressão recebe perfis sobrepostos.
- Assinatura: Sundial em Sobre, Persistence no diretório, Between nos convites, Ascent na instalação. A revelação lateral troca a estampa conforme o foco, a escolha ou a abertura de detalhes. Uma só fonte de estado: os controles HTML, via `:has()`.
- Emoção: a familiaridade de um diretório, com uma assinatura gráfica própria.
- Verbo: encaixar. A seta avança, as tintas se alinham e a arte se registra no mesmo quadrado.
- Foto: as três silhuetas na margem do título, acima das duas organizações reais, sem molduras de cartões.

## Capa · Sinal compartilhado

A página inicial é um cartaz técnico monocromático. MEGA e MIND, desenhados em contorno tracejado, ocupam cantos opostos. Entre eles, três linhas recuadas de três em três caracteres combinam texto e pictogramas. O sinal simétrico liga as duas metades da marca. Ao focar uma ação, o sinal ganha cor e o tracejado percorre um ciclo curto, exceto com movimento reduzido. Em telas baixas as letras cedem espaço às ações.

O título e as ações são HTML em monoespaçada do sistema. Os SVGs são decorativos. Sobre abre a explicação e a vinheta Sundial num popover nativo. A aba central da Fila, as ações nas bordas e o rodapé acompanham todas as páginas.

## Telas internas

- **Painel, pessoas, instalação e guia**: o título em degraus fica à esquerda no desktop, com o conteúdo à direita. Abaixo de 981 px, o texto vem logo depois do título em uma coluna. O índice numerado do guia leva às seções por âncoras. A lista de organizações começa sempre na mesma altura, inclusive ao abrir convites e computador.
- **Login, convites e autorizações**: uma única decisão central, com os contornos de MEGA e MIND nas margens. Em telas estreitas, os desenhos passam para cima e para baixo do formulário. Conta, acesso e validade são pares de rótulo e valor. Identificadores, e-mails e comandos preservam a caixa original.
- **Spectrum**: uma vinheta pequena de cada vez. Persistence no painel e em pessoas, Between no login e nos convites, Ascent na instalação, Choir no guia e Sundial em Sobre. Os SVGs usam a paleta laranja original. A textura só aparece nas artes. O texto sempre explica a situação, mesmo se as imagens não carregarem.

## Sistema

Tema automático (`prefers-color-scheme`): sobre branco, tinta `#171715`, apoio `#65655f`, realce `#a93610`; sobre preto, tinta `#fafafa`, apoio `#adada8`, realce `#ff9a33`. As linhas contínuas abrem e fecham a lista; as tracejadas separam os itens. Ações principais usam contorno arredondado e campos de entrada têm cantos retos.

Monoespaçada do sistema. Títulos de seção em caixa alta, rótulos de 12–13 px, leitura de 13–14 px com entrelinha de 1,65, campos de texto de 16 px. Cabeçalho e rodapé têm 5% de margem de cada lado. Conteúdo central de até 1440 px, leitura de até 76ch e formulário de login de até 440 px.

Interações nativas: popover, details e âncoras. As artes mudam em 340 ms, os controles em 180 ms. Nada se move em repouso. Com movimento reduzido, o estado muda sem transição.
