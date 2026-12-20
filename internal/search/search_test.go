package search

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

func TestFTS5SearchAndSnippet(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	ctx := context.Background()
	err = d.WithWriteLock(func() error {
		if _, err := d.SQL().ExecContext(ctx, `INSERT INTO asignaturas(slug, nombre, orden, visible) VALUES('civil', 'Derecho Civil', 1, 1)`); err != nil {
			return err
		}
		_, err := d.SQL().ExecContext(
			ctx,
			`INSERT INTO documentos(asignatura_id, tipo, codigo, titulo, estado, markdown, html_cache, toc_json, content_hash, version, updated_at, updated_by)
			 VALUES(1, 'apunte', '001', 'T01: Contratos y obligaciones', 'publicado', 'La autonomía privada y la representación en el negocio jurídico según el Código Civil.', '<p>...</p>', '[]', 'abc', 1, '2026-12-20T00:00:00Z', 'test')`,
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	if err := ReindexDoc(ctx, d, 1, "T01: Contratos y obligaciones", "La autonomía privada y la representación en el negocio jurídico según el Código Civil.", "civil", "apunte", "001"); err != nil {
		t.Fatalf("reindex failed: %v", err)
	}
	// Search without accents should match accented text (remove_diacritics 2)
	hits, err := Search(ctx, d, "representacion", "", "", 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	if !strings.Contains(hits[0].Snippet, "<mark>") {
		t.Fatalf("expected highlighted snippet, got: %q", hits[0].Snippet)
	}
	if err := DeleteDoc(ctx, d, 1); err != nil {
		t.Fatalf("delete doc from fts failed: %v", err)
	}
	hits2, err := Search(ctx, d, "representacion", "", "", 10)
	if err != nil || len(hits2) != 0 {
		t.Fatalf("expected 0 hits after delete, got %d (err=%v)", len(hits2), err)
	}
}
