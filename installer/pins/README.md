# Pins dos assistentes

Um pacote de produção só é montado quando existe um arquivo de pins revisado, no formato `sha256sum`, com os três assistentes da plataforma:

```
<sha256>  completo.sh
<sha256>  terminal.sh
<sha256>  agente.sh
```

No Windows, os nomes terminam em `.ps1`. Calcule os hashes sobre os bytes exatos servidos por `/baixar/<modo>/megamind.<ext>` do site de produção depois da revisão dos assistentes, e passe o arquivo em `--pins` (Mac) ou `-Pins` (Windows). Este diretório não traz pins de produção, porque ainda não existe um assistente revisado e publicado.
