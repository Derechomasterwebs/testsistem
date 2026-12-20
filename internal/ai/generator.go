package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/content"
	"github.com/Derechomasterwebs/testsistem/internal/db"
	"github.com/Derechomasterwebs/testsistem/internal/importer"
	"github.com/Derechomasterwebs/testsistem/internal/search"
)

// Provider represents a configured OpenAI-compatible LLM API endpoint.
type Provider struct {
	ID         int64
	Name       string
	BaseURL    string
	APIKey     string
	Model      string
	Priority   int
	Enabled    bool
	DailyLimit int
	UsedToday  int
	UsageDate  string
	LastError  string
}

// Job records an AI generation run for auditing in /admin.
type Job struct {
	ID           int64
	Kind         string
	Asignatura   string
	Codigo       string
	ProviderName string
	Status       string
	Summary      string
	ErrorMsg     string
	CreatedAt    string
}

// Service manages multi-provider LLM calls with rotation/fallback, automatic
// outline generation (esquemas), and incremental test bank expansion.
type Service struct {
	db         *db.DB
	httpClient *http.Client
	inflightMu sync.Mutex
	inflight   map[string]bool
}

func NewService(database *db.DB) *Service {
	return &Service{
		db:         database,
		httpClient: &http.Client{Timeout: 120 * time.Second},
		inflight:   make(map[string]bool),
	}
}

// ListProviders returns all configured API providers ordered by priority.
func (s *Service) ListProviders(ctx context.Context) ([]Provider, error) {
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT id, name, base_url, api_key, model, priority, enabled, daily_limit, used_today, usage_date, last_error
		 FROM ai_providers ORDER BY priority ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		var p Provider
		var en int
		if err := rows.Scan(&p.ID, &p.Name, &p.BaseURL, &p.APIKey, &p.Model, &p.Priority, &en, &p.DailyLimit, &p.UsedToday, &p.UsageDate, &p.LastError); err != nil {
			return nil, err
		}
		p.Enabled = en == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListJobs returns recent AI generation jobs.
func (s *Service) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT id, kind, asignatura, codigo, provider_name, status, summary, error_msg, created_at
		 FROM ai_jobs ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.Kind, &j.Asignatura, &j.Codigo, &j.ProviderName, &j.Status, &j.Summary, &j.ErrorMsg, &j.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// SaveProvider inserts a new AI provider configuration.
func (s *Service) SaveProvider(ctx context.Context, p Provider) error {
	p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	p.Name = strings.TrimSpace(p.Name)
	p.Model = strings.TrimSpace(p.Model)
	p.APIKey = strings.TrimSpace(p.APIKey)
	if p.Name == "" || p.BaseURL == "" || p.Model == "" || p.APIKey == "" {
		return errors.New("nombre, base_url, modelo y api_key son obligatorios")
	}
	if p.DailyLimit <= 0 {
		p.DailyLimit = 100
	}
	en := 0
	if p.Enabled {
		en = 1
	}
	now := time.Now().UTC().Format(time.RFC3339)
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO ai_providers(name, base_url, api_key, model, priority, enabled, daily_limit, used_today, usage_date, last_error, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, 0, '', '', ?)`,
			p.Name, p.BaseURL, p.APIKey, p.Model, p.Priority, en, p.DailyLimit, now,
		)
		return err
	})
}

// ToggleProvider enables or disables a provider.
func (s *Service) ToggleProvider(ctx context.Context, id int64, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `UPDATE ai_providers SET enabled = ? WHERE id = ?`, en, id)
		return err
	})
}

// DeleteProvider removes a provider by ID.
func (s *Service) DeleteProvider(ctx context.Context, id int64) error {
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `DELETE FROM ai_providers WHERE id = ?`, id)
		return err
	})
}

// Chat tries enabled providers in priority order with daily quota tracking.
func (s *Service) Chat(ctx context.Context, systemPrompt, userPrompt string, temperature float64) (string, string, error) {
	providers, err := s.ListProviders(ctx)
	if err != nil {
		return "", "", err
	}
	today := time.Now().UTC().Format("2006-01-02")
	var lastErr error
	tried := 0

	for _, p := range providers {
		if !p.Enabled {
			continue
		}
		used := p.UsedToday
		if p.UsageDate != today {
			used = 0
		}
		if p.DailyLimit > 0 && used >= p.DailyLimit {
			continue
		}
		tried++
		out, err := s.callOpenAICompat(ctx, p, systemPrompt, userPrompt, temperature)
		if err != nil {
			lastErr = fmt.Errorf("%s (%s): %w", p.Name, p.Model, err)
			_ = s.db.WithWriteLock(func() error {
				_, e := s.db.SQL().ExecContext(ctx, `UPDATE ai_providers SET last_error = ? WHERE id = ?`, err.Error(), p.ID)
				return e
			})
			continue
		}
		_ = s.db.WithWriteLock(func() error {
			_, e := s.db.SQL().ExecContext(
				ctx,
				`UPDATE ai_providers SET used_today = ?, usage_date = ?, last_error = '' WHERE id = ?`,
				used+1, today, p.ID,
			)
			return e
		})
		return out, p.Name, nil
	}

	if tried == 0 {
		return "", "", errors.New("no hay proveedores IA activos o todos han agotado su cuota diaria")
	}
	return "", "", lastErr
}

func (s *Service) callOpenAICompat(ctx context.Context, p Provider, systemPrompt, userPrompt string, temperature float64) (string, error) {
	endpoint := p.BaseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	body := map[string]any{
		"model":       p.Model,
		"temperature": temperature,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		msg := string(respBytes)
		if len(msg) > 240 {
			msg = msg[:240]
		}
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", errors.New("respuesta vacía del proveedor IA")
	}
	return parsed.Choices[0].Message.Content, nil
}

// GenerateEsquemaIfMissing creates an esquema for (asigSlug, codigo) from its apunte.
// If force is false and an esquema already exists, it returns nil without calling any API.
func (s *Service) GenerateEsquema(ctx context.Context, asigSlug, codigo string, force bool) (string, error) {
	key := "esq:" + asigSlug + ":" + codigo
	if !s.lockKey(key) {
		return "", errors.New("ya hay una generación en curso para este esquema")
	}
	defer s.unlockKey(key)

	var (
		asigID    int64
		titulo    string
		md        string
		hasEsq    int
		existingM string
	)
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT a.id, d.titulo, d.markdown
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE a.slug = ? AND d.tipo = 'apunte' AND d.codigo = ?`,
		asigSlug, codigo,
	).Scan(&asigID, &titulo, &md)
	if err != nil {
		return "", fmt.Errorf("apunte no encontrado (%s/%s): %w", asigSlug, codigo, err)
	}
	_ = s.db.SQL().QueryRowContext(
		ctx,
		`SELECT 1, markdown FROM documentos WHERE asignatura_id = ? AND tipo = 'esquema' AND codigo = ?`,
		asigID, codigo,
	).Scan(&hasEsq, &existingM)
	if hasEsq == 1 && !force && strings.TrimSpace(existingM) != "" {
		return existingM, nil
	}

	userPrompt := fmt.Sprintf("Asignatura: %s\nTema: %s\n\nDocumento fuente (.md):\n%s", asigSlug, titulo, trimForPrompt(md, 42000))
	out, providerName, err := s.Chat(ctx, EsquemaSystemPrompt, userPrompt, 0.25)
	if err != nil {
		s.recordJob(ctx, "esquema", asigSlug, codigo, providerName, "error", "", err.Error())
		return "", err
	}
	out = strings.TrimSpace(out)
	htmlOut, tocJSON, hash, err := content.RenderMarkdown(out)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var docID int64
	err = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO documentos(asignatura_id, tipo, codigo, titulo, estado, markdown, html_cache, toc_json, content_hash, generated_ai, version, updated_at, updated_by)
			 VALUES(?, 'esquema', ?, ?, 'publicado', ?, ?, ?, ?, 1, 1, ?, ?)
			 ON CONFLICT(asignatura_id, tipo, codigo) DO UPDATE SET
			   titulo = excluded.titulo,
			   markdown = excluded.markdown,
			   html_cache = excluded.html_cache,
			   toc_json = excluded.toc_json,
			   content_hash = excluded.content_hash,
			   generated_ai = 1,
			   version = documentos.version + 1,
			   updated_at = excluded.updated_at,
			   updated_by = excluded.updated_by`,
			asigID, codigo, titulo, out, htmlOut, tocJSON, hash, now, "ai:"+providerName,
		)
		if err != nil {
			return err
		}
		return s.db.SQL().QueryRowContext(
			ctx,
			`SELECT id FROM documentos WHERE asignatura_id = ? AND tipo = 'esquema' AND codigo = ?`,
			asigID, codigo,
		).Scan(&docID)
	})
	if err != nil {
		return "", err
	}
	_ = search.ReindexDoc(ctx, s.db, docID, titulo, out, asigSlug, "esquema", codigo)
	s.recordJob(ctx, "esquema", asigSlug, codigo, providerName, "ok", fmt.Sprintf("Esquema generado (%d chars)", len(out)), "")
	return out, nil
}

// ExpandTestBank generates a new batch of non-duplicate test questions grounded
// in the topic's apunte Markdown, keeping all existing questions intact.
func (s *Service) ExpandTestBank(ctx context.Context, asigSlug, codigo string, batchSize int, kind string) (int, error) {
	if batchSize <= 0 {
		batchSize = 10
	}
	if kind == "" {
		kind = "test_expand"
	}
	key := "test:" + asigSlug + ":" + codigo
	if !s.lockKey(key) {
		return 0, errors.New("ya hay una generación de test en curso para este tema")
	}
	defer s.unlockKey(key)

	var (
		asigID      int64
		titulo      string
		md          string
		contentHash string
	)
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT a.id, d.titulo, d.markdown, d.content_hash
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE a.slug = ? AND d.tipo = 'apunte' AND d.codigo = ?`,
		asigSlug, codigo,
	).Scan(&asigID, &titulo, &md, &contentHash)
	if err != nil {
		return 0, fmt.Errorf("apunte no encontrado (%s/%s): %w", asigSlug, codigo, err)
	}

	bancoID, err := importer.UpsertTestBank(ctx, s.db, asigID, codigo, fmt.Sprintf("Test %s — %s", asigSlug, titulo), contentHash)
	if err != nil {
		return 0, err
	}

	// Summarize existing questions so the model avoids repeating rules/angles.
	rows, _ := s.db.SQL().QueryContext(ctx, `SELECT pregunta FROM test_preguntas WHERE banco_id = ? ORDER BY id DESC LIMIT 40`, bancoID)
	var existing []string
	if rows != nil {
		for rows.Next() {
			var q string
			if err := rows.Scan(&q); err == nil {
				if len(q) > 140 {
					q = q[:140] + "..."
				}
				existing = append(existing, "- "+q)
			}
		}
		rows.Close()
	}

	temaCode := "T" + strings.TrimLeft(codigo, "0")
	if temaCode == "T" {
		temaCode = "T00"
	} else if len(temaCode) == 2 {
		temaCode = "T0" + strings.TrimPrefix(temaCode, "T")
	}

	var prompt strings.Builder
	fmt.Fprintf(&prompt, "Genera exactamente %d preguntas NUEVAS de alta dificultad tipo Examen de Acceso a la Abogacía.\n", batchSize)
	fmt.Fprintf(&prompt, "Asignatura: %s | Código de tema para el campo \"tema\": %s | Título: %s\n", asigSlug, temaCode, titulo)
	if kind == "test_update" {
		prompt.WriteString("El tema ha sido actualizado recientemente: mantén la compatibilidad con el banco existente y céntrate prioritariamente en novedades, excepciones, plazos o apartados no cubiertos.\n")
	}
	if len(existing) > 0 {
		prompt.WriteString("\nPreguntas YA existentes (NO las repitas ni parafrasees el mismo supuesto):\n")
		prompt.WriteString(strings.Join(existing, "\n"))
		prompt.WriteString("\n")
	}
	prompt.WriteString("\nDocumento fuente (.md):\n")
	prompt.WriteString(trimForPrompt(md, 40000))

	out, providerName, err := s.Chat(ctx, TestSystemPrompt, prompt.String(), 0.4)
	if err != nil {
		s.recordJob(ctx, kind, asigSlug, codigo, providerName, "error", "", err.Error())
		return 0, err
	}
	pregs, err := importer.ParseRegistrarPreguntas(out)
	if err != nil {
		s.recordJob(ctx, kind, asigSlug, codigo, providerName, "error", "", err.Error())
		return 0, err
	}
	added, err := importer.InsertPreguntas(ctx, s.db, bancoID, pregs, contentHash, true)
	if err != nil {
		s.recordJob(ctx, kind, asigSlug, codigo, providerName, "error", "", err.Error())
		return 0, err
	}
	s.recordJob(ctx, kind, asigSlug, codigo, providerName, "ok", fmt.Sprintf("Añadidas %d/%d preguntas nuevas", added, len(pregs)), "")
	log.Printf("[ai] %s %s/%s: +%d preguntas (%s)", kind, asigSlug, codigo, added, providerName)
	return added, nil
}

func (s *Service) recordJob(ctx context.Context, kind, asig, codigo, provider, status, summary, errMsg string) {
	_ = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO ai_jobs(kind, asignatura, codigo, provider_name, status, summary, error_msg, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			kind, asig, codigo, provider, status, summary, errMsg, time.Now().UTC().Format(time.RFC3339),
		)
		return err
	})
}

func (s *Service) lockKey(key string) bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if s.inflight[key] {
		return false
	}
	s.inflight[key] = true
	return true
}

func (s *Service) unlockKey(key string) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	delete(s.inflight, key)
}

func trimForPrompt(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "\n\n[...contenido truncado por longitud...]"
}

// CountMissingContent returns how many populated apuntes lack an esquema or a test bank.
func (s *Service) CountMissingContent(ctx context.Context) (missingEsquemas int, missingTests int) {
	_ = s.db.SQL().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE d.tipo = 'apunte' AND TRIM(d.markdown) != ''
		   AND NOT EXISTS (
		     SELECT 1 FROM documentos e
		     WHERE e.asignatura_id = d.asignatura_id AND e.tipo = 'esquema' AND e.codigo = d.codigo AND TRIM(e.markdown) != ''
		   )`,
	).Scan(&missingEsquemas)

	_ = s.db.SQL().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE d.tipo = 'apunte' AND TRIM(d.markdown) != ''
		   AND NOT EXISTS (
		     SELECT 1 FROM test_bancos b
		     JOIN test_preguntas p ON p.banco_id = b.id AND p.activa = 1
		     WHERE b.asignatura_id = d.asignatura_id AND b.codigo = d.codigo
		   )`,
	).Scan(&missingTests)
	return missingEsquemas, missingTests
}

// RunMissingContentSweep scans populated apuntes for missing esquemas or empty/missing
// test banks and generates up to maxTopics items per run using configured AI providers.
func (s *Service) RunMissingContentSweep(ctx context.Context, batchSize, maxTopics int) (int, int, error) {
	if !s.lockKey("__sweep__") {
		return 0, 0, errors.New("ya hay una revisión automática en curso")
	}
	defer s.unlockKey("__sweep__")

	if maxTopics <= 0 {
		maxTopics = 3
	}
	if batchSize <= 0 {
		batchSize = 10
	}

	type candidate struct {
		slug       string
		codigo     string
		needEsq    bool
		needTest   bool
	}
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT a.slug, d.codigo,
		        NOT EXISTS (
		          SELECT 1 FROM documentos e
		          WHERE e.asignatura_id = d.asignatura_id AND e.tipo = 'esquema' AND e.codigo = d.codigo AND TRIM(e.markdown) != ''
		        ) AS need_esq,
		        NOT EXISTS (
		          SELECT 1 FROM test_bancos b
		          JOIN test_preguntas p ON p.banco_id = b.id AND p.activa = 1
		          WHERE b.asignatura_id = d.asignatura_id AND b.codigo = d.codigo
		        ) AS need_test
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE d.tipo = 'apunte' AND TRIM(d.markdown) != ''
		 ORDER BY a.orden ASC, d.codigo ASC`,
	)
	if err != nil {
		return 0, 0, err
	}
	var list []candidate
	for rows.Next() {
		var c candidate
		var ne, nt int
		if err := rows.Scan(&c.slug, &c.codigo, &ne, &nt); err == nil {
			c.needEsq = ne == 1
			c.needTest = nt == 1
			if c.needEsq || c.needTest {
				list = append(list, c)
			}
		}
	}
	rows.Close()

	var esqDone, testDone, ops int
	for _, c := range list {
		if ctx.Err() != nil || ops >= maxTopics {
			break
		}
		if c.needEsq {
			if _, err := s.GenerateEsquema(ctx, c.slug, c.codigo, false); err != nil {
				log.Printf("[ai-sweep] esquema %s/%s error: %v", c.slug, c.codigo, err)
				// Stop immediately if no providers are available / quota exhausted
				if strings.Contains(err.Error(), "no hay proveedores") {
					return esqDone, testDone, err
				}
			} else {
				esqDone++
			}
			ops++
			if ops >= maxTopics {
				break
			}
		}
		if c.needTest && ctx.Err() == nil {
			if _, err := s.ExpandTestBank(ctx, c.slug, c.codigo, batchSize, "test_missing"); err != nil {
				log.Printf("[ai-sweep] test %s/%s error: %v", c.slug, c.codigo, err)
				if strings.Contains(err.Error(), "no hay proveedores") {
					return esqDone, testDone, err
				}
			} else {
				testDone++
			}
			ops++
		}
	}
	return esqDone, testDone, nil
}
