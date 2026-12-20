-- Esquema inicial de testserver (SQLite WAL + FTS5)

CREATE TABLE IF NOT EXISTS app_config (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

-- Tokens efímeros de administración generados por CLI (`testserver access`)
CREATE TABLE IF NOT EXISTS admin_tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash   TEXT NOT NULL UNIQUE,
    label        TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL,
    last_used_at TEXT,
    revoked_at   TEXT
);

-- Usuarios autenticados vía Telegram con flujo de aprobación
CREATE TABLE IF NOT EXISTS users (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    telegram_id           INTEGER NOT NULL UNIQUE,
    username              TEXT NOT NULL DEFAULT '',
    first_name            TEXT NOT NULL DEFAULT '',
    last_name             TEXT NOT NULL DEFAULT '',
    photo_url             TEXT NOT NULL DEFAULT '',
    status                TEXT NOT NULL DEFAULT 'pending', -- pending | approved | rejected
    can_approve_telegram  INTEGER NOT NULL DEFAULT 0,      -- 1 = puede aprobar/rechazar desde el bot
    last_login_at         TEXT,
    created_at            TEXT NOT NULL,
    reviewed_at           TEXT,
    reviewed_by           TEXT NOT NULL DEFAULT ''
);

-- Sesiones de usuario (cookie HttpOnly)
CREATE TABLE IF NOT EXISTS user_sessions (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash  TEXT NOT NULL UNIQUE,
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL
);

-- Códigos OTP temporales para inicio de sesión mediante bot de Telegram
CREATE TABLE IF NOT EXISTS telegram_login_codes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    code_hash   TEXT NOT NULL UNIQUE,
    telegram_id INTEGER NOT NULL,
    username    TEXT NOT NULL DEFAULT '',
    first_name  TEXT NOT NULL DEFAULT '',
    last_name   TEXT NOT NULL DEFAULT '',
    expires_at  TEXT NOT NULL,
    used_at     TEXT
);

-- Asignaturas
CREATE TABLE IF NOT EXISTS asignaturas (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    slug    TEXT NOT NULL UNIQUE,
    nombre  TEXT NOT NULL,
    orden   INTEGER NOT NULL DEFAULT 0,
    visible INTEGER NOT NULL DEFAULT 1
);

-- Apuntes y esquemas en Markdown con HTML/TOC pre-renderizado en servidor
CREATE TABLE IF NOT EXISTS documentos (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    asignatura_id INTEGER NOT NULL REFERENCES asignaturas(id) ON DELETE CASCADE,
    tipo          TEXT NOT NULL,                          -- apunte | esquema
    codigo        TEXT NOT NULL,                          -- ej. 001, 015, 901
    titulo        TEXT NOT NULL,
    estado        TEXT NOT NULL DEFAULT 'publicado',      -- publicado | borrador | iniciado
    markdown      TEXT NOT NULL DEFAULT '',
    html_cache    TEXT NOT NULL DEFAULT '',
    toc_json      TEXT NOT NULL DEFAULT '[]',
    content_hash  TEXT NOT NULL DEFAULT '',
    generated_ai  INTEGER NOT NULL DEFAULT 0,
    version       INTEGER NOT NULL DEFAULT 1,
    updated_at    TEXT NOT NULL,
    updated_by    TEXT NOT NULL DEFAULT 'system',
    UNIQUE(asignatura_id, tipo, codigo)
);

-- Historial de revisiones de apuntes y esquemas (rollback desde /admin)
CREATE TABLE IF NOT EXISTS documento_revisiones (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    documento_id INTEGER NOT NULL REFERENCES documentos(id) ON DELETE CASCADE,
    markdown     TEXT NOT NULL,
    titulo       TEXT NOT NULL,
    nota_cambio  TEXT NOT NULL DEFAULT '',
    author       TEXT NOT NULL DEFAULT 'admin',
    created_at   TEXT NOT NULL
);

-- Índice de búsqueda de texto completo (FTS5) en servidor
CREATE VIRTUAL TABLE IF NOT EXISTS documentos_fts USING fts5(
    titulo,
    markdown,
    asignatura_slug,
    tipo,
    codigo,
    content='',
    tokenize='unicode61 remove_diacritics 2'
);

-- Citas legales extraídas de cada apunte para enlazar a leyessistema
CREATE TABLE IF NOT EXISTS citas_apuntes (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    documento_id INTEGER NOT NULL REFERENCES documentos(id) ON DELETE CASCADE,
    norma_slug   TEXT NOT NULL,
    id_boe       TEXT NOT NULL,
    articulo     TEXT NOT NULL,
    texto_cita   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_citas_doc ON citas_apuntes(documento_id);

-- Bancos de test (uno por tema/archivo) y preguntas individuales
CREATE TABLE IF NOT EXISTS test_bancos (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    asignatura_id INTEGER NOT NULL REFERENCES asignaturas(id) ON DELETE CASCADE,
    codigo        TEXT NOT NULL,
    titulo        TEXT NOT NULL,
    source_hash   TEXT NOT NULL DEFAULT '',
    updated_at    TEXT NOT NULL,
    UNIQUE(asignatura_id, codigo)
);

CREATE TABLE IF NOT EXISTS test_preguntas (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    banco_id       INTEGER NOT NULL REFERENCES test_bancos(id) ON DELETE CASCADE,
    tema           TEXT NOT NULL DEFAULT '',
    pregunta       TEXT NOT NULL,
    pregunta_hash  TEXT NOT NULL,
    opciones_json  TEXT NOT NULL,
    correcta_idx   INTEGER NOT NULL,
    explicacion    TEXT NOT NULL DEFAULT '',
    source_hash    TEXT NOT NULL DEFAULT '', -- hash del apunte al que cubre
    generated_ai   INTEGER NOT NULL DEFAULT 0,
    activa         INTEGER NOT NULL DEFAULT 1,
    created_at     TEXT NOT NULL,
    UNIQUE(banco_id, pregunta_hash)
);
CREATE INDEX IF NOT EXISTS idx_preguntas_banco ON test_preguntas(banco_id, activa);

-- Historial de respuestas de cada usuario (seguimiento para auto-expansión de tests)
CREATE TABLE IF NOT EXISTS user_test_attempts (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    pregunta_id  INTEGER NOT NULL REFERENCES test_preguntas(id) ON DELETE CASCADE,
    selected_idx INTEGER NOT NULL,
    is_correct   INTEGER NOT NULL,
    answered_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attempts_user_preg ON user_test_attempts(user_id, pregunta_id);

-- Proveedores / claves API de IA configurables en /admin (rotación y fallback)
CREATE TABLE IF NOT EXISTS ai_providers (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL,
    base_url    TEXT NOT NULL,
    api_key     TEXT NOT NULL,
    model       TEXT NOT NULL,
    priority    INTEGER NOT NULL DEFAULT 10,
    enabled     INTEGER NOT NULL DEFAULT 1,
    daily_limit INTEGER NOT NULL DEFAULT 100,
    used_today  INTEGER NOT NULL DEFAULT 0,
    usage_date  TEXT NOT NULL DEFAULT '',
    last_error  TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
);

-- Registro de ejecuciones de generación automática (tests / esquemas)
CREATE TABLE IF NOT EXISTS ai_jobs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    kind          TEXT NOT NULL,             -- test_expand | test_update | esquema
    asignatura    TEXT NOT NULL DEFAULT '',
    codigo        TEXT NOT NULL DEFAULT '',
    provider_name TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL,             -- running | ok | error
    summary       TEXT NOT NULL DEFAULT '',
    error_msg     TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL
);

-- Registro de lectura por usuario (sustituye localStorage)
CREATE TABLE IF NOT EXISTS user_read_progress (
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    documento_id INTEGER NOT NULL REFERENCES documentos(id) ON DELETE CASCADE,
    read_at      TEXT NOT NULL,
    PRIMARY KEY(user_id, documento_id)
);
