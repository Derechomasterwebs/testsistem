package web

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/auth"
)

type bankSummary struct {
	AsignaturaSlug string
	AsignaturaName string
	Codigo         string
	Titulo         string
	Total          int
	Answered       int
	AccuracyPct    int
}

type testAsigCard struct {
	Slug        string
	Nombre      string
	Bancos      int
	Total       int
	Answered    int
	AccuracyPct int
}

// handleTestsAsignaturas renders step 1: "Elige asignatura" for tests.
func (s *Server) handleTestsAsignaturas(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := int64(0)
	if u := s.currentUser(r); u != nil {
		userID = u.ID
	}
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT a.slug, a.nombre,
		        COUNT(DISTINCT b.id),
		        (SELECT COUNT(*) FROM test_preguntas p JOIN test_bancos b2 ON b2.id = p.banco_id WHERE b2.asignatura_id = a.id AND p.activa = 1),
		        (SELECT COUNT(DISTINCT p.id) FROM test_preguntas p JOIN test_bancos b2 ON b2.id = p.banco_id JOIN user_test_attempts ut ON ut.pregunta_id = p.id WHERE b2.asignatura_id = a.id AND ut.user_id = ?),
		        COALESCE((SELECT ROUND(100.0 * SUM(ut.is_correct) / COUNT(*)) FROM test_preguntas p JOIN test_bancos b2 ON b2.id = p.banco_id JOIN user_test_attempts ut ON ut.pregunta_id = p.id WHERE b2.asignatura_id = a.id AND ut.user_id = ?), 0)
		 FROM asignaturas a
		 JOIN test_bancos b ON b.asignatura_id = a.id
		 GROUP BY a.id
		 ORDER BY a.orden ASC, a.nombre ASC`,
		userID, userID,
	)
	var asigs []testAsigCard
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var c testAsigCard
			var acc float64
			if err := rows.Scan(&c.Slug, &c.Nombre, &c.Bancos, &c.Total, &c.Answered, &acc); err == nil {
				c.AccuracyPct = int(acc)
				asigs = append(asigs, c)
			}
		}
	}
	s.render(w, "tests.html", struct {
		baseData
		Step     string
		Asigs    []testAsigCard
		AsigSlug string
		AsigName string
		Banks    []bankSummary
		Bank     *bankSummary
		Mode     string
	}{
		baseData: baseData{Title: "Tests — Elige asignatura", User: s.currentUser(r)},
		Step:     "asigs",
		Asigs:    asigs,
	}, http.StatusOK)
}

// handleTestsTemas renders step 2: "Elige tema" for the selected test subject.
func (s *Server) handleTestsTemas(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	slug := r.PathValue("asig")
	var asigName string
	if err := s.db.SQL().QueryRowContext(ctx, `SELECT nombre FROM asignaturas WHERE slug = ?`, slug).Scan(&asigName); err != nil {
		http.NotFound(w, r)
		return
	}
	userID := int64(0)
	if u := s.currentUser(r); u != nil {
		userID = u.ID
	}
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT a.slug, a.nombre, b.codigo, b.titulo,
		        (SELECT COUNT(*) FROM test_preguntas p WHERE p.banco_id = b.id AND p.activa = 1),
		        (SELECT COUNT(DISTINCT p.id) FROM test_preguntas p
		         JOIN user_test_attempts ut ON ut.pregunta_id = p.id
		         WHERE p.banco_id = b.id AND ut.user_id = ?),
		        COALESCE((SELECT ROUND(100.0 * SUM(ut.is_correct) / COUNT(*)) FROM test_preguntas p
		         JOIN user_test_attempts ut ON ut.pregunta_id = p.id
		         WHERE p.banco_id = b.id AND ut.user_id = ?), 0)
		 FROM test_bancos b
		 JOIN asignaturas a ON a.id = b.asignatura_id
		 WHERE a.slug = ?
		 ORDER BY b.codigo ASC`,
		userID, userID, slug,
	)
	var banks []bankSummary
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var b bankSummary
			var acc float64
			if err := rows.Scan(&b.AsignaturaSlug, &b.AsignaturaName, &b.Codigo, &b.Titulo, &b.Total, &b.Answered, &acc); err == nil {
				b.AccuracyPct = int(acc)
				banks = append(banks, b)
			}
		}
	}
	s.render(w, "tests.html", struct {
		baseData
		Step     string
		Asigs    []testAsigCard
		AsigSlug string
		AsigName string
		Banks    []bankSummary
		Bank     *bankSummary
		Mode     string
	}{
		baseData: baseData{Title: "Tests — " + asigName, User: s.currentUser(r)},
		Step:     "temas",
		AsigSlug: slug,
		AsigName: asigName,
		Banks:    banks,
	}, http.StatusOK)
}

func (s *Server) handleTestRunner(w http.ResponseWriter, r *http.Request) {
	asig := r.PathValue("asig")
	codigo := r.PathValue("codigo")
	var b bankSummary
	err := s.db.SQL().QueryRowContext(
		r.Context(),
		`SELECT a.slug, a.nombre, b.codigo, b.titulo
		 FROM test_bancos b
		 JOIN asignaturas a ON a.id = b.asignatura_id
		 WHERE a.slug = ? AND b.codigo = ?`,
		asig, codigo,
	).Scan(&b.AsignaturaSlug, &b.AsignaturaName, &b.Codigo, &b.Titulo)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, "tests.html", struct {
		baseData
		Step     string
		Asigs    []testAsigCard
		AsigSlug string
		AsigName string
		Banks    []bankSummary
		Bank     *bankSummary
		Mode     string
	}{
		baseData: baseData{Title: b.Titulo, User: s.currentUser(r)},
		Step:     "runner",
		AsigSlug: asig,
		AsigName: b.AsignaturaName,
		Bank:     &b,
		Mode:     r.URL.Query().Get("mode"),
	}, http.StatusOK)
}

func (s *Server) handleAPITestBank(w http.ResponseWriter, r *http.Request) {
	asig := r.PathValue("asig")
	codigo := r.PathValue("codigo")
	mode := r.URL.Query().Get("mode")
	userID := int64(0)
	if u := s.currentUser(r); u != nil {
		userID = u.ID
	}
	filterSQL := ""
	if mode == "pending" && userID > 0 {
		// Only unanswered questions or questions whose latest attempt was wrong.
		filterSQL = ` AND (
			NOT EXISTS(SELECT 1 FROM user_test_attempts ut WHERE ut.user_id = ? AND ut.pregunta_id = p.id)
			OR (SELECT ut2.is_correct FROM user_test_attempts ut2 WHERE ut2.user_id = ? AND ut2.pregunta_id = p.id ORDER BY ut2.id DESC LIMIT 1) = 0
		)`
	}
	args := []any{userID, asig, codigo}
	if filterSQL != "" {
		args = append(args, userID, userID)
	}
	rows, err := s.db.SQL().QueryContext(
		r.Context(),
		`SELECT p.id, p.tema, p.pregunta, p.opciones_json, p.correcta_idx, p.explicacion,
		        EXISTS(SELECT 1 FROM user_test_attempts ut WHERE ut.user_id = ? AND ut.pregunta_id = p.id) AS seen
		 FROM test_preguntas p
		 JOIN test_bancos b ON b.id = p.banco_id
		 JOIN asignaturas a ON a.id = b.asignatura_id
		 WHERE a.slug = ? AND b.codigo = ? AND p.activa = 1`+filterSQL+`
		 ORDER BY seen ASC, RANDOM()`,
		args...,
	)
	if err != nil {
		http.Error(w, "error cargando test", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type qOut struct {
		ID          int64    `json:"id"`
		Tema        string   `json:"tema"`
		Pregunta    string   `json:"pregunta"`
		Opciones    []string `json:"opciones"`
		Correcta    int      `json:"correcta"`
		Explicacion string   `json:"explicacion"`
		Seen        bool     `json:"seen"`
	}
	var out []qOut
	for rows.Next() {
		var q qOut
		var opJSON string
		var seen int
		if err := rows.Scan(&q.ID, &q.Tema, &q.Pregunta, &opJSON, &q.Correcta, &q.Explicacion, &seen); err != nil {
			continue
		}
		_ = json.Unmarshal([]byte(opJSON), &q.Opciones)
		q.Seen = seen == 1
		out = append(out, q)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"questions": out})
}

func (s *Server) handleAPIReadProgress(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if u == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var req struct {
		DocID      int64  `json:"doc_id"`
		ScrollPct  int    `json:"scroll_pct"`
		LastAnchor string `json:"last_anchor"`
		Completed  bool   `json:"completed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DocID <= 0 {
		http.Error(w, "payload inválido", http.StatusBadRequest)
		return
	}
	if req.ScrollPct < 0 {
		req.ScrollPct = 0
	}
	if req.ScrollPct > 100 {
		req.ScrollPct = 100
	}
	comp := 0
	if req.Completed || req.ScrollPct >= 95 {
		comp = 1
	}
	_ = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			r.Context(),
			`INSERT INTO user_read_progress(user_id, documento_id, read_at, scroll_pct, last_anchor, completed)
			 VALUES(?, ?, ?, ?, ?, ?)
			 ON CONFLICT(user_id, documento_id) DO UPDATE SET
			   read_at = excluded.read_at,
			   scroll_pct = excluded.scroll_pct,
			   last_anchor = excluded.last_anchor,
			   completed = CASE WHEN excluded.completed = 1 THEN 1 ELSE user_read_progress.completed END`,
			u.ID, req.DocID, time.Now().UTC().Format(time.RFC3339), req.ScrollPct, req.LastAnchor, comp,
		)
		return err
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleAPITestAnswer(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if u == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var req struct {
		PreguntaID  int64  `json:"pregunta_id"`
		SelectedIdx int    `json:"selected_idx"`
		Asig        string `json:"asig"`
		Codigo      string `json:"codigo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PreguntaID <= 0 {
		http.Error(w, "payload inválido", http.StatusBadRequest)
		return
	}
	var correcta int
	if err := s.db.SQL().QueryRowContext(r.Context(), `SELECT correcta_idx FROM test_preguntas WHERE id = ?`, req.PreguntaID).Scan(&correcta); err != nil {
		http.NotFound(w, r)
		return
	}
	isCorrect := 0
	if req.SelectedIdx == correcta {
		isCorrect = 1
	}
	_ = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			r.Context(),
			`INSERT INTO user_test_attempts(user_id, pregunta_id, selected_idx, is_correct, answered_at)
			 VALUES(?, ?, ?, ?, ?)`,
			u.ID, req.PreguntaID, req.SelectedIdx, isCorrect, time.Now().UTC().Format(time.RFC3339),
		)
		return err
	})

	// Trigger automatic AI test expansion when user finishes >= AIExpandThreshold of the bank
	cfg := s.getCfg()
	if cfg.AIAutoEnabled && req.Asig != "" && req.Codigo != "" {
		go s.maybeAutoExpandBank(u.ID, req.Asig, req.Codigo, cfg.AIExpandThreshold, cfg.AIBatchSize)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "correct": isCorrect == 1})
}

func (s *Server) maybeAutoExpandBank(userID int64, asig, codigo string, threshold float64, batchSize int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var total, answered int
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT (SELECT COUNT(*) FROM test_preguntas p WHERE p.banco_id = b.id AND p.activa = 1),
		        (SELECT COUNT(DISTINCT p.id) FROM test_preguntas p
		         JOIN user_test_attempts ut ON ut.pregunta_id = p.id
		         WHERE p.banco_id = b.id AND ut.user_id = ?)
		 FROM test_bancos b
		 JOIN asignaturas a ON a.id = b.asignatura_id
		 WHERE a.slug = ? AND b.codigo = ?`,
		userID, asig, codigo,
	).Scan(&total, &answered)
	if err != nil || total == 0 {
		return
	}
	if float64(answered)/float64(total) >= threshold {
		if _, err := s.ai.ExpandTestBank(ctx, asig, codigo, batchSize, "test_expand"); err != nil {
			log.Printf("[ai] auto-expand %s/%s skipped: %v", asig, codigo, err)
		}
	}
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func _unusedAuthRef(_ auth.User) {}
