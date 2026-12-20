# testserver (`testsistem`)

Servidor autoalojado en **Go + SQLite (WAL + FTS5)** para servir apuntes, esquemas y tests de Derecho sin carga pesada en el navegador, sin Cloudflare Access y sin archivos sueltos en Git.

## Características

- **SSR ligero en servidor:** Markdown pre-renderizado (`goldmark`), índice lateral (TOC) y modo libro imprimible.
- **Búsqueda instantánea en servidor:** SQLite FTS5 (`unicode61 remove_diacritics 2`).
- **Sin audios ni chat IA heredados:** diseño limpio y rápido.
- **Autenticación doble:**
  - **Panel `/admin`:** tokens efímeros por CLI (`testserver access`), igual que `leyessistema`.
  - **Usuarios:** login vía **Telegram** (Login Widget HMAC-SHA256 y código OTP por bot `/login`) con **aprobación/rechazo** en `/admin` o directamente desde el **bot de Telegram** por los usuarios marcados como aprobadores.
- **Migración desde GitHub:** `testserver import-github --repo Derechomasterwebs/tests` (omite `audios/`).
- **Automatización IA opcional (múltiples proveedores API con fallback):**
  - Generación automática de **esquemas** cuando un tema no tiene uno.
  - Seguimiento por usuario de preguntas respondidas y **auto-expansión de tests** cuando se completa casi todo el banco o cambia el contenido del tema.
- **Empaquetado `.deb` + repo APT en GitHub Pages** (`amd64` y `arm64`).

## Instalación rápida (APT)

```bash
curl -fsSL https://derechomasterwebs.github.io/testsistem/key.gpg | sudo gpg --dearmor -o /usr/share/keyrings/testserver.gpg
echo "deb [signed-by=/usr/share/keyrings/testserver.gpg] https://derechomasterwebs.github.io/testsistem stable main" | sudo tee /etc/apt/sources.list.d/testserver.list
sudo apt update && sudo apt install testserver
```

## Primeros pasos

```bash
# 1. Importar apuntes, esquemas y tests desde el repo antiguo (sin audios)
sudo testserver import-github --repo Derechomasterwebs/tests

# 2. Generar un token temporal para entrar en /admin/login
sudo testserver access
```

## Desarrollo local

```bash
go test ./...
go build -o testserver ./cmd/testserver
DATA_DIR=./data LISTEN_ADDR=:8081 ./testserver serve
```