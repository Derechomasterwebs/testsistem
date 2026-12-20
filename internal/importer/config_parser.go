package importer

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

// ConfigTema represents a single topic slot declared inside APUNTES_CONFIG.
type ConfigTema struct {
	ID      string `json:"id"`
	Titulo  string `json:"titulo"`
	Archivo string `json:"archivo"`
}

// ConfigAsignatura represents a subject block declared inside APUNTES_CONFIG.
type ConfigAsignatura struct {
	Asignatura string       `json:"asignatura"`
	ID         string       `json:"id"`
	Temas      []ConfigTema `json:"temas"`
}

// SyncStats reports how many subjects/slots were processed from APUNTES_CONFIG.
type SyncStats struct {
	Asignaturas int
	TemasTotal  int
	Creados     int
	Actualizados int
}

var (
	reConfigAsigBlock = regexp.MustCompile(`(?s)asignatura\s*:\s*"([^"]+)"\s*,\s*id\s*:\s*"([^"]+)"\s*,\s*temas\s*:\s*\[(.*?)\]`)
	reConfigTemaObj   = regexp.MustCompile(`(?s)\{[^}]*?id\s*:\s*"([^"]+)"[^}]*?titulo\s*:\s*"([^"]+)"(?:[^}]*?archivo\s*:\s*"([^"]*)")?[^}]*\}`)
)

// ParseApuntesConfigJS parses the exact `const APUNTES_CONFIG = [ ... ];` format
// (also accepts JSON if the user pastes valid JSON).
func ParseApuntesConfigJS(raw string) ([]ConfigAsignatura, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("la declaración APUNTES_CONFIG está vacía")
	}
	// Try direct JSON first
	if strings.HasPrefix(trimmed, "[") {
		var out []ConfigAsignatura
		if err := json.Unmarshal([]byte(trimmed), &out); err == nil && len(out) > 0 {
			return out, nil
		}
	}
	matches := reConfigAsigBlock.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no se encontraron bloques válidos con asignatura, id y temas")
	}
	var out []ConfigAsignatura
	for _, m := range matches {
		asig := ConfigAsignatura{
			Asignatura: strings.TrimSpace(m[1]),
			ID:         strings.ToLower(strings.TrimSpace(m[2])),
		}
		for _, tm := range reConfigTemaObj.FindAllStringSubmatch(m[3], -1) {
			codigo := strings.TrimSpace(tm[1])
			titulo := strings.TrimSpace(tm[2])
			archivo := strings.TrimSpace(tm[3])
			if archivo == "" {
				archivo = fmt.Sprintf("apuntes/%s/%s.md", asig.ID, codigo)
			}
			asig.Temas = append(asig.Temas, ConfigTema{
				ID:      codigo,
				Titulo:  titulo,
				Archivo: archivo,
			})
		}
		out = append(out, asig)
	}
	return out, nil
}

// SyncApuntesConfig creates/updates subjects (preserving exact order) and ensures
// every declared topic has a slot in `documentos` without overwriting existing Markdown.
func SyncApuntesConfig(ctx context.Context, database *db.DB, raw string) (SyncStats, error) {
	blocks, err := ParseApuntesConfigJS(raw)
	if err != nil {
		return SyncStats{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var stats SyncStats

	err = database.WithWriteLock(func() error {
		for ai, block := range blocks {
			if block.ID == "" {
				continue
			}
			if block.Asignatura == "" {
				block.Asignatura = block.ID
			}
			_, err := database.SQL().ExecContext(
				ctx,
				`INSERT INTO asignaturas(slug, nombre, orden, visible) VALUES(?, ?, ?, 1)
				 ON CONFLICT(slug) DO UPDATE SET nombre = excluded.nombre, orden = excluded.orden, visible = 1`,
				block.ID, block.Asignatura, ai+1,
			)
			if err != nil {
				return err
			}
			var asigID int64
			if err := database.SQL().QueryRowContext(ctx, `SELECT id FROM asignaturas WHERE slug = ?`, block.ID).Scan(&asigID); err != nil {
				return err
			}
			stats.Asignaturas++

			for _, t := range block.Temas {
				if t.ID == "" || t.Titulo == "" {
					continue
				}
				stats.TemasTotal++
				var existingID int64
				err := database.SQL().QueryRowContext(
					ctx,
					`SELECT id FROM documentos WHERE asignatura_id = ? AND tipo = 'apunte' AND codigo = ?`,
					asigID, t.ID,
				).Scan(&existingID)
				if err != nil {
					// Create empty slot ready to paste/upload Markdown
					_, err = database.SQL().ExecContext(
						ctx,
						`INSERT INTO documentos(asignatura_id, tipo, codigo, titulo, estado, markdown, html_cache, toc_json, content_hash, version, updated_at, updated_by)
						 VALUES(?, 'apunte', ?, ?, 'borrador', '', '', '[]', '', 1, ?, 'apuntes-config')`,
						asigID, t.ID, t.Titulo, now,
					)
					if err != nil {
						return err
					}
					stats.Creados++
				} else {
					// Keep existing Markdown untouched; only update title to match declaration
					_, err = database.SQL().ExecContext(
						ctx,
						`UPDATE documentos SET titulo = ? WHERE id = ?`,
						t.Titulo, existingID,
					)
					if err != nil {
						return err
					}
					stats.Actualizados++
				}
			}
		}
		return nil
	})
	return stats, err
}

// ExportApuntesConfigJS regenerates the live `const APUNTES_CONFIG = [ ... ];`
// snippet directly from SQLite so the admin always edits a single source of truth.
func ExportApuntesConfigJS(ctx context.Context, database *db.DB) string {
	rows, err := database.SQL().QueryContext(
		ctx,
		`SELECT a.slug, a.nombre, d.codigo, d.titulo
		 FROM asignaturas a
		 LEFT JOIN documentos d ON d.asignatura_id = a.id AND d.tipo = 'apunte'
		 ORDER BY a.orden ASC, a.nombre ASC, d.codigo ASC`,
	)
	if err != nil {
		return "const APUNTES_CONFIG = [];\n"
	}
	defer rows.Close()

	var blocks []ConfigAsignatura
	idx := make(map[string]int)
	for rows.Next() {
		var slug, nombre string
		var codigo, titulo *string
		if err := rows.Scan(&slug, &nombre, &codigo, &titulo); err != nil {
			continue
		}
		pos, ok := idx[slug]
		if !ok {
			pos = len(blocks)
			idx[slug] = pos
			blocks = append(blocks, ConfigAsignatura{Asignatura: nombre, ID: slug})
		}
		if codigo != nil && titulo != nil {
			blocks[pos].Temas = append(blocks[pos].Temas, ConfigTema{
				ID:      *codigo,
				Titulo:  *titulo,
				Archivo: fmt.Sprintf("apuntes/%s/%s.md", slug, *codigo),
			})
		}
	}

	var b strings.Builder
	b.WriteString("const APUNTES_CONFIG = [\n")
	for bi, bl := range blocks {
		b.WriteString("  {\n")
		fmt.Fprintf(&b, "    asignatura: %q,\n", bl.Asignatura)
		fmt.Fprintf(&b, "    id: %q,\n", bl.ID)
		b.WriteString("    temas: [\n")
		for ti, t := range bl.Temas {
			comma := ","
			if ti == len(bl.Temas)-1 {
				comma = ""
			}
			fmt.Fprintf(&b, "      { id: %q, titulo: %q, archivo: %q }%s\n", t.ID, t.Titulo, t.Archivo, comma)
		}
		b.WriteString("    ]\n")
		if bi < len(blocks)-1 {
			b.WriteString("  },\n")
		} else {
			b.WriteString("  }\n")
		}
	}
	b.WriteString("];\n")
	return b.String()
}
