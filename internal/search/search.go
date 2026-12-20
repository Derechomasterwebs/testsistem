package search

import (
	"context"
	"strings"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

// Hit represents a single server-side FTS5 search result.
type Hit struct {
	DocID          int64
	AsignaturaSlug string
	AsignaturaName string
	Tipo           string
	Codigo         string
	Titulo         string
	Snippet        string
}

// ReindexDoc replaces the FTS5 entry for a single document.
func ReindexDoc(ctx context.Context, database *db.DB, docID int64, titulo, markdown, asigSlug, tipo, codigo string) error {
	return database.WithWriteLock(func() error {
		_, _ = database.SQL().ExecContext(ctx, `DELETE FROM documentos_fts WHERE rowid = ?`, docID)
		_, err := database.SQL().ExecContext(
			ctx,
			`INSERT INTO documentos_fts(rowid, titulo, markdown, asignatura_slug, tipo, codigo)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			docID, titulo, markdown, asigSlug, tipo, codigo,
		)
		return err
	})
}

// DeleteDoc removes a document from FTS5.
func DeleteDoc(ctx context.Context, database *db.DB, docID int64) error {
	return database.WithWriteLock(func() error {
		_, err := database.SQL().ExecContext(ctx, `DELETE FROM documentos_fts WHERE rowid = ?`, docID)
		return err
	})
}

// RebuildAll drops and rebuilds the entire documentos_fts index from SQLite.
func RebuildAll(ctx context.Context, database *db.DB) (int, error) {
	rows, err := database.SQL().QueryContext(
		ctx,
		`SELECT d.id, d.titulo, d.markdown, a.slug, d.tipo, d.codigo
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id`,
	)
	if err != nil {
		return 0, err
	}
	type item struct {
		id       int64
		titulo   string
		markdown string
		slug     string
		tipo     string
		codigo   string
	}
	var all []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.titulo, &it.markdown, &it.slug, &it.tipo, &it.codigo); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, it)
	}
	rows.Close()

	err = database.WithWriteLock(func() error {
		if _, err := database.SQL().ExecContext(ctx, `DELETE FROM documentos_fts`); err != nil {
			return err
		}
		stmt, err := database.SQL().PrepareContext(
			ctx,
			`INSERT INTO documentos_fts(rowid, titulo, markdown, asignatura_slug, tipo, codigo) VALUES(?, ?, ?, ?, ?, ?)`,
		)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, it := range all {
			if _, err := stmt.ExecContext(ctx, it.id, it.titulo, it.markdown, it.slug, it.tipo, it.codigo); err != nil {
				return err
			}
		}
		return nil
	})
	return len(all), err
}

// Search queries documentos_fts with safe prefix/token matching and returns snippets.
func Search(ctx context.Context, database *db.DB, rawQuery, asigFilter, tipoFilter string, limit int) ([]Hit, error) {
	q := buildFTSQuery(rawQuery)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	args := []any{q}
	where := `WHERE documentos_fts MATCH ?`
	if strings.TrimSpace(asigFilter) != "" {
		where += ` AND a.slug = ?`
		args = append(args, strings.TrimSpace(asigFilter))
	}
	if strings.TrimSpace(tipoFilter) != "" {
		where += ` AND d.tipo = ?`
		args = append(args, strings.TrimSpace(tipoFilter))
	}
	args = append(args, limit)

	rows, err := database.SQL().QueryContext(
		ctx,
		`SELECT d.id, a.slug, a.nombre, d.tipo, d.codigo, d.titulo,
		        snippet(documentos_fts, 1, '<mark>', '</mark>', '…', 22)
		 FROM documentos_fts
		 JOIN documentos d ON d.id = documentos_fts.rowid
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 `+where+`
		 ORDER BY bm25(documentos_fts, 6.0, 1.0, 0.5, 0.2, 0.2)
		 LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.DocID, &h.AsignaturaSlug, &h.AsignaturaName, &h.Tipo, &h.Codigo, &h.Titulo, &h.Snippet); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

func buildFTSQuery(raw string) string {
	var tokens []string
	for _, tok := range strings.Fields(raw) {
		clean := strings.Map(func(r rune) rune {
			if r == '"' || r == '*' || r == '(' || r == ')' || r == ':' || r == '^' || r == '-' {
				return ' '
			}
			return r
		}, tok)
		clean = strings.TrimSpace(clean)
		if len(clean) < 2 {
			continue
		}
		tokens = append(tokens, `"`+clean+`"*`)
	}
	return strings.Join(tokens, " AND ")
}
