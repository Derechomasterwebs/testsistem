package importer

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/content"
	"github.com/Derechomasterwebs/testsistem/internal/db"
	"github.com/Derechomasterwebs/testsistem/internal/search"
)

// Stats summarizes the result of a migration run.
type Stats struct {
	Asignaturas int
	Apuntes     int
	Esquemas    int
	BancosTest  int
	Preguntas   int
}

// PreguntaDTO matches the schema used by `registrarPreguntas([...])` in the legacy repo.
type PreguntaDTO struct {
	Pregunta    string   `json:"pregunta"`
	Opciones    []string `json:"opciones"`
	Correcta    int      `json:"correcta"`
	Explicacion string   `json:"explicacion"`
	Tema        string   `json:"tema"`
}

// ImportFromGitHub downloads a tarball from GitHub (public repo or with optional token)
// and imports asignaturas, apuntes, esquemas, and tests into SQLite. Audios are skipped.
func ImportFromGitHub(ctx context.Context, database *db.DB, repo, branch, token string) (Stats, error) {
	if branch == "" {
		branch = "main"
	}
	url := fmt.Sprintf("https://codeload.github.com/%s/tar.gz/refs/heads/%s", strings.Trim(repo, "/"), branch)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return Stats{}, fmt.Errorf("descargar tarball de GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Stats{}, fmt.Errorf("GitHub devolvió HTTP %d para %s (%s)", resp.StatusCode, repo, branch)
	}

	tmpDir, err := os.MkdirTemp("", "testserver-import-*")
	if err != nil {
		return Stats{}, err
	}
	defer os.RemoveAll(tmpDir)

	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return Stats{}, err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Stats{}, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// Strip top-level repo-<branch>/ directory
		_, rel, ok := strings.Cut(hdr.Name, "/")
		if !ok || rel == "" {
			continue
		}
		// Explicitly skip audios/ (deprecated) and other heavy unneeded assets
		if strings.HasPrefix(rel, "audios/") || strings.HasPrefix(rel, ".git/") {
			continue
		}
		if !(rel == "apuntes_config.js" || rel == "esquemas_config.js" || rel == "config.js" ||
			rel == "apuntes_fechas.js" ||
			strings.HasPrefix(rel, "apuntes/") && strings.HasSuffix(rel, ".md") ||
			strings.HasPrefix(rel, "esquemas/") && strings.HasSuffix(rel, ".md") ||
			strings.HasPrefix(rel, "test/") && strings.HasSuffix(rel, ".js")) {
			continue
		}
		target := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return Stats{}, err
		}
		f, err := os.Create(target)
		if err != nil {
			return Stats{}, err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return Stats{}, err
		}
		f.Close()
	}

	return ImportFromDir(ctx, database, tmpDir)
}

var (
	reAsigHeader   = regexp.MustCompile(`asignatura\s*:\s*"([^"]+)"\s*,\s*id\s*:\s*"([^"]+)"`)
	reTemaEntry    = regexp.MustCompile(`\{\s*id\s*:\s*"([^"]+)"\s*,\s*titulo\s*:\s*"([^"]+)"\s*,\s*archivo\s*:\s*"([^"]+)"\s*\}`)
	reFechaEntry   = regexp.MustCompile(`"([^"]+\.md)"\s*:\s*"([^"]+)"`)
	reRegistrarArr = regexp.MustCompile(`(?s)registrarPreguntas\s*\(\s*(\[.*\])\s*\)\s*;?`)
)

// ImportFromDir imports content from a local checkout of the legacy `tests` repo.
func ImportFromDir(ctx context.Context, database *db.DB, rootDir string) (Stats, error) {
	var stats Stats
	now := time.Now().UTC().Format(time.RFC3339)

	// Load optional last-modified dates from apuntes_fechas.js
	fechas := make(map[string]string)
	if b, err := os.ReadFile(filepath.Join(rootDir, "apuntes_fechas.js")); err == nil {
		for _, m := range reFechaEntry.FindAllStringSubmatch(string(b), -1) {
			fechas[m[1]] = m[2]
		}
	}

	asigIDBySlug := make(map[string]int64)
	ensureAsig := func(slug, nombre string, orden int) (int64, error) {
		slug = strings.TrimSpace(slug)
		if id, ok := asigIDBySlug[slug]; ok {
			return id, nil
		}
		if nombre == "" {
			nombre = strings.Title(slug)
		}
		var id int64
		err := database.WithWriteLock(func() error {
			_, err := database.SQL().ExecContext(
				ctx,
				`INSERT INTO asignaturas(slug, nombre, orden, visible) VALUES(?, ?, ?, 1)
				 ON CONFLICT(slug) DO UPDATE SET nombre = excluded.nombre`,
				slug, nombre, orden,
			)
			if err != nil {
				return err
			}
			return database.SQL().QueryRowContext(ctx, `SELECT id FROM asignaturas WHERE slug = ?`, slug).Scan(&id)
		})
		if err != nil {
			return 0, err
		}
		asigIDBySlug[slug] = id
		stats.Asignaturas++
		return id, nil
	}

	importConfigDocs := func(configFile, tipo string) error {
		b, err := os.ReadFile(filepath.Join(rootDir, configFile))
		if err != nil {
			return nil
		}
		text := string(b)
		asigMatches := reAsigHeader.FindAllStringSubmatchIndex(text, -1)
		for idx, loc := range asigMatches {
			nombre := text[loc[2]:loc[3]]
			slug := text[loc[4]:loc[5]]
			end := len(text)
			if idx+1 < len(asigMatches) {
				end = asigMatches[idx+1][0]
			}
			chunk := text[loc[0]:end]
			asigID, err := ensureAsig(slug, nombre, idx+1)
			if err != nil {
				return err
			}
			for _, tm := range reTemaEntry.FindAllStringSubmatch(chunk, -1) {
				codigo := strings.TrimSpace(tm[1])
				titulo := strings.TrimSpace(tm[2])
				archivo := strings.TrimSpace(tm[3])
				estado := "publicado"
				if strings.Contains(titulo, "/iniciado/") {
					estado = "iniciado"
					titulo = strings.ReplaceAll(titulo, "/iniciado/", "")
					titulo = strings.TrimSpace(titulo)
				}
				mdBytes, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(archivo)))
				if err != nil {
					continue
				}
				md := string(mdBytes)
				htmlOut, tocJSON, hash, err := content.RenderMarkdown(md)
				if err != nil {
					return err
				}
				updatedAt := now
				relKey := strings.TrimPrefix(strings.TrimPrefix(archivo, "apuntes/"), "esquemas/")
				if f, ok := fechas[relKey]; ok && f != "" {
					updatedAt = f
				}
				var docID int64
				err = database.WithWriteLock(func() error {
					_, err := database.SQL().ExecContext(
						ctx,
						`INSERT INTO documentos(asignatura_id, tipo, codigo, titulo, estado, markdown, html_cache, toc_json, content_hash, version, updated_at, updated_by)
						 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, 'github-import')
						 ON CONFLICT(asignatura_id, tipo, codigo) DO UPDATE SET
						   titulo = excluded.titulo,
						   estado = excluded.estado,
						   markdown = excluded.markdown,
						   html_cache = excluded.html_cache,
						   toc_json = excluded.toc_json,
						   content_hash = excluded.content_hash,
						   updated_at = excluded.updated_at`,
						asigID, tipo, codigo, titulo, estado, md, htmlOut, tocJSON, hash, updatedAt,
					)
					if err != nil {
						return err
					}
					return database.SQL().QueryRowContext(
						ctx,
						`SELECT id FROM documentos WHERE asignatura_id = ? AND tipo = ? AND codigo = ?`,
						asigID, tipo, codigo,
					).Scan(&docID)
				})
				if err != nil {
					return err
				}
				if tipo == "apunte" {
					stats.Apuntes++
				} else {
					stats.Esquemas++
				}
				_ = search.ReindexDoc(ctx, database, docID, titulo, md, slug, tipo, codigo)
			}
		}
		return nil
	}

	if err := importConfigDocs("apuntes_config.js", "apunte"); err != nil {
		return stats, err
	}
	if err := importConfigDocs("esquemas_config.js", "esquema"); err != nil {
		return stats, err
	}

	// Import all test/**/*.js files
	testRoot := filepath.Join(rootDir, "test")
	_ = filepath.WalkDir(testRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".js" {
			return nil
		}
		rel, err := filepath.Rel(testRoot, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) < 2 {
			return nil
		}
		slug := parts[0]
		if slug == "example" {
			return nil
		}
		codigo := strings.TrimSuffix(parts[1], ".js")
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		pregs, err := ParseRegistrarPreguntas(string(b))
		if err != nil || len(pregs) == 0 {
			return nil
		}
		asigID, err := ensureAsig(slug, slug, 99)
		if err != nil {
			return err
		}
		titulo := fmt.Sprintf("Test %s — Tema %s", slug, codigo)
		bancoID, err := UpsertTestBank(ctx, database, asigID, codigo, titulo, "")
		if err != nil {
			return err
		}
		stats.BancosTest++
		n, err := InsertPreguntas(ctx, database, bancoID, pregs, "", false)
		if err != nil {
			return err
		}
		stats.Preguntas += n
		return nil
	})

	return stats, nil
}

// ParseRegistrarPreguntas extracts the JSON array inside `registrarPreguntas([...])`.
func ParseRegistrarPreguntas(raw string) ([]PreguntaDTO, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimPrefix(raw, "```javascript")
		raw = strings.TrimPrefix(raw, "```js")
		raw = strings.TrimPrefix(raw, "```json")
		raw = strings.TrimPrefix(raw, "```")
		if idx := strings.LastIndex(raw, "```"); idx >= 0 {
			raw = raw[:idx]
		}
		raw = strings.TrimSpace(raw)
	}
	var jsonPart string
	if m := reRegistrarArr.FindStringSubmatch(raw); m != nil {
		jsonPart = m[1]
	} else if strings.HasPrefix(raw, "[") {
		jsonPart = raw
	} else {
		return nil, fmt.Errorf("no se encontró registrarPreguntas([...]) ni array JSON válido")
	}
	// Tolerate trailing commas before ] or }
	reTrailing := regexp.MustCompile(`,\s*([}\]])`)
	jsonPart = reTrailing.ReplaceAllString(jsonPart, "$1")

	var out []PreguntaDTO
	if err := json.Unmarshal([]byte(jsonPart), &out); err != nil {
		return nil, fmt.Errorf("parsear preguntas JSON: %w", err)
	}
	return out, nil
}

// UpsertTestBank creates or updates a test bank and returns its ID.
func UpsertTestBank(ctx context.Context, database *db.DB, asigID int64, codigo, titulo, sourceHash string) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	var id int64
	err := database.WithWriteLock(func() error {
		_, err := database.SQL().ExecContext(
			ctx,
			`INSERT INTO test_bancos(asignatura_id, codigo, titulo, source_hash, updated_at)
			 VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(asignatura_id, codigo) DO UPDATE SET
			   titulo = CASE WHEN excluded.titulo != '' THEN excluded.titulo ELSE test_bancos.titulo END,
			   source_hash = CASE WHEN excluded.source_hash != '' THEN excluded.source_hash ELSE test_bancos.source_hash END,
			   updated_at = excluded.updated_at`,
			asigID, codigo, titulo, sourceHash, now,
		)
		if err != nil {
			return err
		}
		return database.SQL().QueryRowContext(ctx, `SELECT id FROM test_bancos WHERE asignatura_id = ? AND codigo = ?`, asigID, codigo).Scan(&id)
	})
	return id, err
}

// InsertPreguntas inserts non-duplicate questions into a bank and returns how many were added.
func InsertPreguntas(ctx context.Context, database *db.DB, bancoID int64, pregs []PreguntaDTO, sourceHash string, generatedAI bool) (int, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	aiFlag := 0
	if generatedAI {
		aiFlag = 1
	}
	inserted := 0
	err := database.WithWriteLock(func() error {
		stmt, err := database.SQL().PrepareContext(
			ctx,
			`INSERT OR IGNORE INTO test_preguntas(banco_id, tema, pregunta, pregunta_hash, opciones_json, correcta_idx, explicacion, source_hash, generated_ai, activa, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, p := range pregs {
			q := strings.TrimSpace(p.Pregunta)
			if q == "" || len(p.Opciones) < 2 || p.Correcta < 0 || p.Correcta >= len(p.Opciones) {
				continue
			}
			hash := questionHash(q)
			opJSON, _ := json.Marshal(p.Opciones)
			res, err := stmt.ExecContext(ctx, bancoID, strings.TrimSpace(p.Tema), q, hash, string(opJSON), p.Correcta, strings.TrimSpace(p.Explicacion), sourceHash, aiFlag, now)
			if err != nil {
				return err
			}
			if aff, _ := res.RowsAffected(); aff > 0 {
				inserted++
			}
		}
		return nil
	})
	return inserted, err
}

func questionHash(q string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(q), " "))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}
