package importer

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

func TestSyncAndExportApuntesConfig(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "cfg.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	raw := `const APUNTES_CONFIG = [
  {
    asignatura: "Derecho Civil",
    id: "civil",
    temas: [
      { id: "001", titulo: "T01: Contratos", archivo: "apuntes/civil/001.md" },
      { id: "002", titulo: "T02: Representación", archivo: "apuntes/civil/002.md" }
    ]
  }
];`

	ctx := context.Background()
	st, err := SyncApuntesConfig(ctx, d, raw)
	if err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if st.Asignaturas != 1 || st.TemasTotal != 2 || st.Creados != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	// Re-syncing should keep slots intact and report 0 new created.
	st2, err := SyncApuntesConfig(ctx, d, raw)
	if err != nil || st2.Creados != 0 || st2.Actualizados != 2 {
		t.Fatalf("expected idempotent re-sync, got err=%v stats=%+v", err, st2)
	}
	exp := ExportApuntesConfigJS(ctx, d)
	if !strings.Contains(exp, `asignatura: "Derecho Civil"`) || !strings.Contains(exp, `id: "002"`) {
		t.Fatalf("unexpected export:\n%s", exp)
	}
}
