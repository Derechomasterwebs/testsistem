-- Reemplazar documentos_fts (content='' contentless) por tabla FTS5 completa
-- para que snippet(), bm25() y DELETE funcionen correctamente.
DROP TABLE IF EXISTS documentos_fts;
CREATE VIRTUAL TABLE documentos_fts USING fts5(
    titulo,
    markdown,
    asignatura_slug,
    tipo,
    codigo,
    tokenize='unicode61 remove_diacritics 2'
);
INSERT INTO documentos_fts(rowid, titulo, markdown, asignatura_slug, tipo, codigo)
SELECT d.id, d.titulo, d.markdown, a.slug, d.tipo, d.codigo
FROM documentos d
JOIN asignaturas a ON a.id = d.asignatura_id;
