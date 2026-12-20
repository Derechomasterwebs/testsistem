package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/ai"
	"github.com/Derechomasterwebs/testsistem/internal/assets"
	"github.com/Derechomasterwebs/testsistem/internal/auth"
	"github.com/Derechomasterwebs/testsistem/internal/config"
	"github.com/Derechomasterwebs/testsistem/internal/content"
	"github.com/Derechomasterwebs/testsistem/internal/db"
	"github.com/Derechomasterwebs/testsistem/internal/pdf"
	"github.com/Derechomasterwebs/testsistem/internal/search"
)

// Server wires together HTTP SSR routes, Telegram auth, /admin, and AI jobs.
type Server struct {
	cfg      config.Config
	cfgMu    sync.RWMutex
	db       *db.DB
	admin    *auth.Store
	users    *auth.UserStore
	ai       *ai.Service
	pdfQueue *pdf.Queue
	tmpl     map[string]*template.Template
	version  string
	loginMu  sync.Mutex
	attempts map[string][]time.Time
}

func NewServer(cfg config.Config, database *db.DB, version string) (*Server, error) {
	s := &Server{
		cfg:      cfg,
		db:       database,
		admin:    auth.NewStore(database),
		ai:       ai.NewService(database),
		tmpl:     make(map[string]*template.Template),
		version:  version,
		attempts: make(map[string][]time.Time),
	}
	s.users = auth.NewUserStore(
		database,
		cfg.UserSessionTTL,
		func() string { return s.getCfg().TelegramBotToken },
		func() string { return s.getCfg().SiteURL },
	)
	s.pdfQueue = pdf.NewQueue(cfg.PDFCacheDir, s.users.SendDocument)

	pages := []string{"login.html", "home.html", "temas.html", "doc.html", "search.html", "tests.html", "libro.html", "admin_login.html", "admin.html"}
	for _, p := range pages {
		t, err := template.New("layout").ParseFS(assets.FS, "templates/layout.html", "templates/"+p)
		if err != nil {
			return nil, err
		}
		s.tmpl[p] = t
	}
	return s, nil
}

func (s *Server) getCfg() config.Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

func (s *Server) ReloadConfig(ctx context.Context) {
	ov, err := s.db.GetAllConfig(ctx)
	if err != nil {
		return
	}
	s.cfgMu.Lock()
	s.cfg.ApplyOverrides(ov)
	s.cfgMu.Unlock()
}

func (s *Server) StartBackground(ctx context.Context) {
	s.pdfQueue.Start(ctx)
	if s.getCfg().TelegramPollEnabled {
		go s.users.StartTelegramBotPolling(ctx)
	}
	go func() {
		s.users.CleanupExpiredAuth(ctx)
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.users.CleanupExpiredAuth(ctx)
			}
		}
	}()
	// Periodic AI cron: checks if populated apuntes lack esquemas or tests and generates them
	go func() {
		var lastRun time.Time
		t := time.NewTicker(1 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cfg := s.getCfg()
				if !cfg.AICronEnabled {
					continue
				}
				interval := cfg.AICronInterval
				if interval < 15*time.Minute {
					interval = 6 * time.Hour
				}
				if !lastRun.IsZero() && time.Since(lastRun) < interval {
					continue
				}
				lastRun = time.Now()
				sweepCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
				esq, tst, err := s.ai.RunMissingContentSweep(sweepCtx, cfg.AIBatchSize, cfg.AICronBatchMax)
				cancel()
				if err != nil {
					log.Printf("[ai-cron] error: %v", err)
				} else if esq > 0 || tst > 0 {
					log.Printf("[ai-cron] generados %d esquemas y %d tests", esq, tst)
				}
			}
		}
	}()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	staticSub, _ := fs.Sub(assets.FS, "static")
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(staticSub)))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		staticHandler.ServeHTTP(w, r)
	}))

	// Health (public)
	mux.HandleFunc("GET /health", s.handleHealth)

	// Telegram user login/logout (public)
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("GET /auth/telegram", s.handleTelegramWidgetCallback)
	mux.HandleFunc("GET /auth/telegram/magic", s.handleTelegramMagicLink)
	mux.HandleFunc("POST /auth/telegram/otp", s.handleTelegramOTPSubmit)
	mux.HandleFunc("GET /auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// Admin CLI-token auth
	mux.HandleFunc("GET /admin/login", s.handleAdminLoginPage)
	mux.HandleFunc("POST /admin/login", s.handleAdminLoginSubmit)
	mux.HandleFunc("POST /admin/logout", s.handleAdminLogout)
	mux.HandleFunc("GET /admin", s.requireAdmin(s.handleAdminDashboard))
	mux.HandleFunc("POST /admin/config/apuntes-sync", s.requireAdmin(s.handleAdminSyncApuntesConfig))
	mux.HandleFunc("POST /admin/doc/save", s.requireAdmin(s.handleAdminDocSave))
	mux.HandleFunc("POST /admin/doc/upload-slot", s.requireAdmin(s.handleAdminDocUploadSlot))
	mux.HandleFunc("POST /admin/doc/delete", s.requireAdmin(s.handleAdminDocDelete))
	mux.HandleFunc("POST /admin/preview", s.requireAdmin(s.handleAdminPreview))
	mux.HandleFunc("POST /admin/user/status", s.requireAdmin(s.handleAdminUserStatus))
	mux.HandleFunc("POST /admin/user/approver", s.requireAdmin(s.handleAdminUserApprover))
	mux.HandleFunc("POST /admin/user/revoke-sessions", s.requireAdmin(s.handleAdminUserRevokeSessions))
	mux.HandleFunc("POST /admin/config/save", s.requireAdmin(s.handleAdminConfigSave))
	mux.HandleFunc("POST /admin/ai/provider/add", s.requireAdmin(s.handleAdminProviderAdd))
	mux.HandleFunc("POST /admin/ai/provider/delete", s.requireAdmin(s.handleAdminProviderDelete))
	mux.HandleFunc("POST /admin/ai/esquema", s.requireAdmin(s.handleAdminGenerateEsquema))
	mux.HandleFunc("POST /admin/ai/test", s.requireAdmin(s.handleAdminGenerateTest))
	mux.HandleFunc("POST /admin/ai/sweep", s.requireAdmin(s.handleAdminRunAISweep))
	mux.HandleFunc("POST /admin/import/github", s.requireAdmin(s.handleAdminImportGitHub))
	mux.HandleFunc("POST /admin/reindex", s.requireAdmin(s.handleAdminReindex))
	mux.HandleFunc("GET /admin/backup/download", s.requireAdmin(s.handleAdminBackupDownload))
	mux.HandleFunc("POST /admin/backup/restore", s.requireAdmin(s.handleAdminBackupRestore))

	// Protected study routes (2-step flow: Elige asignatura -> Elige tema)
	mux.HandleFunc("GET /{$}", s.requireUser(s.handleHome))
	mux.HandleFunc("GET /apuntes", s.requireUser(s.handleHome))
	mux.HandleFunc("GET /apuntes/{asig}", s.requireUser(s.handleAsigTemas))
	mux.HandleFunc("GET /apuntes/{asig}/{codigo}", s.requireUser(s.handleDoc("apunte")))
	mux.HandleFunc("GET /esquemas/{asig}/{codigo}", s.requireUser(s.handleDoc("esquema")))
	mux.HandleFunc("GET /libro/{asig}", s.requireUser(s.handleLibro))
	mux.HandleFunc("GET /buscar", s.requireUser(s.handleSearch))
	mux.HandleFunc("GET /tests", s.requireUser(s.handleTestsAsignaturas))
	mux.HandleFunc("GET /tests/{asig}", s.requireUser(s.handleTestsTemas))
	mux.HandleFunc("GET /tests/{asig}/{codigo}", s.requireUser(s.handleTestRunner))

	// JSON API
	mux.HandleFunc("GET /api/v1/tests/{asig}/{codigo}", s.requireUser(s.handleAPITestBank))
	mux.HandleFunc("POST /api/v1/tests/answer", s.requireUser(s.handleAPITestAnswer))
	mux.HandleFunc("POST /api/v1/read-progress", s.requireUser(s.handleAPIReadProgress))
	mux.HandleFunc("POST /api/v1/pdf/enqueue", s.requireUser(s.handleAPIPDFEnqueue))
	mux.HandleFunc("GET /api/v1/pdf/status/{id}", s.requireUser(s.handleAPIPDFStatus))
	mux.HandleFunc("GET /api/v1/pdf/download/{id}", s.requireUser(s.handleAPIPDFDownload))

	return mux
}

type baseData struct {
	Title    string
	User     *auth.User
	Version  string
	IsReader bool
}

func (s *Server) render(w http.ResponseWriter, page string, data any, status int) {
	t, ok := s.tmpl[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("[web] render %s error: %v", page, err)
	}
}

func (s *Server) currentUser(r *http.Request) *auth.User {
	c, err := r.Cookie(auth.UserCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil
	}
	u, err := s.users.ValidateSession(r.Context(), c.Value)
	if err != nil {
		return nil
	}
	return &u
}

func (s *Server) setUserCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	secure := s.getCfg().CookieSecureAuto && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
	maxAge := int(time.Until(exp).Seconds())
	if maxAge < 0 {
		maxAge = 0
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.UserCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
}

func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.getCfg().RequireUserAuth {
			next(w, r)
			return
		}
		if c, err := r.Cookie(auth.UserCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
			if _, exp, renewed, err := s.users.ValidateSessionWithRenew(r.Context(), c.Value); err == nil {
				if renewed {
					s.setUserCookie(w, r, c.Value, exp)
				}
				next(w, r)
				return
			}
		}
		if _, ok := s.isAdminAuthenticated(r); ok {
			next(w, r)
			return
		}
		target := "/login"
		if r.Method == http.MethodGet && r.URL.RequestURI() != "/" && r.URL.RequestURI() != "" {
			target = "/login?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
}

func safeNextURL(next string) string {
	next = strings.TrimSpace(next)
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/login") {
		return "/"
	}
	return next
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	var docs, pregs int
	_ = s.db.SQL().QueryRowContext(r.Context(), `SELECT COUNT(*) FROM documentos`).Scan(&docs)
	_ = s.db.SQL().QueryRowContext(r.Context(), `SELECT COUNT(*) FROM test_preguntas`).Scan(&pregs)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"version":    s.version,
		"documentos": docs,
		"preguntas":  pregs,
	})
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNextURL(r.URL.Query().Get("next"))
	if s.currentUser(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	cfg := s.getCfg()
	s.render(w, "login.html", struct {
		baseData
		BotUsername string
		SiteURL     string
		Next        string
		Error       string
		Message     string
		Pending     bool
	}{
		baseData:    baseData{Title: "Entrar"},
		BotUsername: cfg.TelegramBotUsername,
		SiteURL:     cfg.SiteURL,
		Next:        next,
		Error:       r.URL.Query().Get("err"),
		Message:     r.URL.Query().Get("msg"),
		Pending:     r.URL.Query().Get("pending") == "1",
	}, http.StatusOK)
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"authenticated": s.currentUser(r) != nil,
	})
}

func (s *Server) handleTelegramWidgetCallback(w http.ResponseWriter, r *http.Request) {
	if !s.allowLoginAttempt(r.RemoteAddr) {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Demasiados intentos. Espera unos minutos."), http.StatusSeeOther)
		return
	}
	next := safeNextURL(r.URL.Query().Get("next"))
	params := make(map[string]string)
	for k, vals := range r.URL.Query() {
		if k == "next" || len(vals) == 0 {
			continue
		}
		params[k] = vals[0]
	}
	payload, err := auth.VerifyTelegramWidget(s.getCfg().TelegramBotToken, params)
	if err != nil {
		http.Redirect(w, r, "/login?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	u, _, err := s.users.UpsertTelegramUser(r.Context(), payload)
	if err != nil {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Error guardando usuario"), http.StatusSeeOther)
		return
	}
	s.finishUserLogin(w, r, u, next)
}

func (s *Server) handleTelegramMagicLink(w http.ResponseWriter, r *http.Request) {
	if !s.allowLoginAttempt(r.RemoteAddr) {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Demasiados intentos. Espera unos minutos."), http.StatusSeeOther)
		return
	}
	next := safeNextURL(r.URL.Query().Get("next"))
	u, err := s.users.ConsumeLoginMagicToken(r.Context(), r.URL.Query().Get("token"))
	if err != nil {
		http.Redirect(w, r, "/login?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	s.finishUserLogin(w, r, u, next)
}

func (s *Server) handleTelegramOTPSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.allowLoginAttempt(r.RemoteAddr) {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Demasiados intentos. Espera unos minutos."), http.StatusSeeOther)
		return
	}
	next := safeNextURL(r.FormValue("next"))
	u, err := s.users.ConsumeLoginOTP(r.Context(), r.FormValue("code"))
	if err != nil {
		http.Redirect(w, r, "/login?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	s.finishUserLogin(w, r, u, next)
}

func (s *Server) finishUserLogin(w http.ResponseWriter, r *http.Request, u auth.User, next string) {
	switch u.Status {
	case auth.UserStatusApproved:
		tok, exp, err := s.users.CreateSession(r.Context(), u.ID)
		if err != nil {
			http.Redirect(w, r, "/login?err="+url.QueryEscape("Error creando sesión"), http.StatusSeeOther)
			return
		}
		s.setUserCookie(w, r, tok, exp)
		http.Redirect(w, r, safeNextURL(next), http.StatusSeeOther)
	case auth.UserStatusRejected:
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Tu acceso ha sido rechazado"), http.StatusSeeOther)
	default:
		http.Redirect(w, r, "/login?pending=1&msg="+url.QueryEscape("Solicitud recibida. En cuanto un administrador te apruebe en Telegram o /admin podrás entrar."), http.StatusSeeOther)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.UserCookieName); err == nil {
		_ = s.users.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: auth.UserCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type temaSummary struct {
	AsignaturaSlug string
	Codigo         string
	Titulo         string
	HasContent     bool
	HasEsquema     bool
	HasTest        bool
	ReadPct        int
	Completed      bool
}

type asigCard struct {
	Slug      string
	Nombre    string
	Temas     int
	ConTexto  int
	Esquemas  int
	Tests     int
	Leidos    int
	PctLeidos int
}

// handleHome shows the clean Portal Hub + "Elige asignatura" step.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.currentUser(r)
	userID := int64(0)
	if u != nil {
		userID = u.ID
	}

	var totalApuntes, totalEsquemas, totalPreguntas int
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM documentos WHERE tipo='apunte' AND TRIM(markdown) != ''`).Scan(&totalApuntes)
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM documentos WHERE tipo='esquema' AND TRIM(markdown) != ''`).Scan(&totalEsquemas)
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM test_preguntas WHERE activa=1`).Scan(&totalPreguntas)

	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT a.slug, a.nombre,
		        (SELECT COUNT(*) FROM documentos d WHERE d.asignatura_id = a.id AND d.tipo = 'apunte'),
		        (SELECT COUNT(*) FROM documentos d WHERE d.asignatura_id = a.id AND d.tipo = 'apunte' AND TRIM(d.markdown) != ''),
		        (SELECT COUNT(*) FROM documentos d WHERE d.asignatura_id = a.id AND d.tipo = 'esquema' AND TRIM(d.markdown) != ''),
		        (SELECT COUNT(*) FROM test_bancos b WHERE b.asignatura_id = a.id),
		        (SELECT COUNT(*) FROM user_read_progress rp
		         JOIN documentos d ON d.id = rp.documento_id
		         WHERE rp.user_id = ? AND rp.completed = 1 AND d.asignatura_id = a.id AND d.tipo = 'apunte')
		 FROM asignaturas a
		 WHERE a.visible = 1
		 ORDER BY a.orden ASC, a.nombre ASC`,
		userID,
	)
	var cards []asigCard
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var c asigCard
			if err := rows.Scan(&c.Slug, &c.Nombre, &c.Temas, &c.ConTexto, &c.Esquemas, &c.Tests, &c.Leidos); err != nil {
				continue
			}
			if c.Temas > 0 {
				c.PctLeidos = (c.Leidos * 100) / c.Temas
			}
			cards = append(cards, c)
		}
	}

	s.render(w, "home.html", struct {
		baseData
		Asignaturas    []asigCard
		TotalAsigs     int
		TotalApuntes   int
		TotalEsquemas  int
		TotalPreguntas int
	}{
		baseData:       baseData{Title: "Portal", User: u},
		Asignaturas:    cards,
		TotalAsigs:     len(cards),
		TotalApuntes:   totalApuntes,
		TotalEsquemas:  totalEsquemas,
		TotalPreguntas: totalPreguntas,
	}, http.StatusOK)
}

// handleAsigTemas shows step 2: "Elige tema" for the selected asignatura.
func (s *Server) handleAsigTemas(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	slug := r.PathValue("asig")
	var asigName string
	if err := s.db.SQL().QueryRowContext(ctx, `SELECT nombre FROM asignaturas WHERE slug = ?`, slug).Scan(&asigName); err != nil {
		http.NotFound(w, r)
		return
	}
	u := s.currentUser(r)
	userID := int64(0)
	if u != nil {
		userID = u.ID
	}

	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT d.codigo, d.titulo, (TRIM(d.markdown) != ''),
		        EXISTS(SELECT 1 FROM documentos e WHERE e.asignatura_id = a.id AND e.tipo = 'esquema' AND e.codigo = d.codigo AND TRIM(e.markdown) != ''),
		        EXISTS(SELECT 1 FROM test_bancos b WHERE b.asignatura_id = a.id AND b.codigo = d.codigo),
		        COALESCE((SELECT rp.scroll_pct FROM user_read_progress rp WHERE rp.user_id = ? AND rp.documento_id = d.id), 0),
		        COALESCE((SELECT rp.completed FROM user_read_progress rp WHERE rp.user_id = ? AND rp.documento_id = d.id), 0)
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE a.slug = ? AND d.tipo = 'apunte'
		 ORDER BY d.codigo ASC`,
		userID, userID, slug,
	)
	var temas []temaSummary
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var t temaSummary
			var hasC, hasE, hasT, comp int
			if err := rows.Scan(&t.Codigo, &t.Titulo, &hasC, &hasE, &hasT, &t.ReadPct, &comp); err != nil {
				continue
			}
			t.AsignaturaSlug = slug
			t.HasContent = hasC == 1
			t.HasEsquema = hasE == 1
			t.HasTest = hasT == 1
			t.Completed = comp == 1
			temas = append(temas, t)
		}
	}

	s.render(w, "temas.html", struct {
		baseData
		Slug   string
		Nombre string
		Temas  []temaSummary
	}{
		baseData: baseData{Title: asigName, User: u},
		Slug:     slug,
		Nombre:   asigName,
		Temas:    temas,
	}, http.StatusOK)
}

type docView struct {
	ID             int64
	AsignaturaSlug string
	AsignaturaName string
	Tipo           string
	Codigo         string
	Titulo         string
	Markdown       string
	HasContent     bool
	WordCount      int
	HTML           template.HTML
	TOC            []content.TOCItem
	GeneratedAI    bool
}

type switcherOption struct {
	Slug   string
	Codigo string
	Label  string
}

func (s *Server) handleDoc(tipo string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		asig := r.PathValue("asig")
		codigo := r.PathValue("codigo")
		var d docView
		var htmlStr, tocJSON string
		var genAI int
		err := s.db.SQL().QueryRowContext(
			ctx,
			`SELECT d.id, a.slug, a.nombre, d.tipo, d.codigo, d.titulo, d.markdown, d.html_cache, d.toc_json, d.generated_ai
			 FROM documentos d
			 JOIN asignaturas a ON a.id = d.asignatura_id
			 WHERE a.slug = ? AND d.tipo = ? AND d.codigo = ?`,
			asig, tipo, codigo,
		).Scan(&d.ID, &d.AsignaturaSlug, &d.AsignaturaName, &d.Tipo, &d.Codigo, &d.Titulo, &d.Markdown, &htmlStr, &tocJSON, &genAI)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		d.GeneratedAI = genAI == 1
		d.HasContent = strings.TrimSpace(d.Markdown) != ""
		var citeCount int
		htmlStr, citeCount = content.LinkifyLegalCitationsWithCount(htmlStr, s.getCfg().LeyesAPIURL)
		hasLeadingH1 := strings.Contains(strings.ToLower(strings.TrimSpace(htmlStr)), "<h1")
		d.HTML = template.HTML(htmlStr)
		_ = json.Unmarshal([]byte(tocJSON), &d.TOC)

		// Load subjects & sibling topics for quick header dropdowns (like legacy apuntes.html)
		var asigs []switcherOption
		if ar, err := s.db.SQL().QueryContext(ctx, `SELECT slug, nombre FROM asignaturas WHERE visible = 1 ORDER BY orden ASC, nombre ASC`); err == nil {
			for ar.Next() {
				var o switcherOption
				if err := ar.Scan(&o.Slug, &o.Label); err == nil {
					asigs = append(asigs, o)
				}
			}
			ar.Close()
		}
		var temas []switcherOption
		if tr, err := s.db.SQL().QueryContext(
			ctx,
			`SELECT d.codigo, d.titulo FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id
			 WHERE a.slug = ? AND d.tipo = ? ORDER BY d.codigo ASC`,
			asig, tipo,
		); err == nil {
			for tr.Next() {
				var o switcherOption
				if err := tr.Scan(&o.Codigo, &o.Label); err == nil {
					temas = append(temas, o)
				}
			}
			tr.Close()
		}

		var readPct int
		var lastAnchor string
		var completed bool
		u := s.currentUser(r)
		if u != nil {
			var comp int
			_ = s.db.SQL().QueryRowContext(
				ctx,
				`SELECT scroll_pct, last_anchor, completed FROM user_read_progress WHERE user_id = ? AND documento_id = ?`,
				u.ID, d.ID,
			).Scan(&readPct, &lastAnchor, &comp)
			completed = comp == 1
		}

		printSiteURL, printWho, printWhen, printWhat := s.printMeta(r, fmt.Sprintf("%s · %s (%s)", d.AsignaturaName, d.Codigo, d.Tipo))

		s.render(w, "doc.html", struct {
			baseData
			Doc          docView
			HTML         template.HTML
			TOC          []content.TOCItem
			Asigs        []switcherOption
			Temas        []switcherOption
			ReadPct      int
			LastAnchor   string
			Completed    bool
			CiteCount    int
			HasLeadingH1 bool
			LeyesAPIURL  string
			PrintSiteURL string
			PrintWho     string
			PrintWhen    string
			PrintWhat    string
		}{
			baseData:     baseData{Title: d.Titulo, User: u, Version: s.version, IsReader: true},
			Doc:          d,
			HTML:         d.HTML,
			TOC:          d.TOC,
			Asigs:        asigs,
			Temas:        temas,
			ReadPct:      readPct,
			LastAnchor:   lastAnchor,
			Completed:    completed,
			CiteCount:    citeCount,
			HasLeadingH1: hasLeadingH1,
			LeyesAPIURL:  s.getCfg().LeyesAPIURL,
			PrintSiteURL: printSiteURL,
			PrintWho:     printWho,
			PrintWhen:    printWhen,
			PrintWhat:    printWhat,
		}, http.StatusOK)
	}
}

func (s *Server) printMeta(r *http.Request, what string) (siteURL, who, when, item string) {
	siteURL = s.getCfg().SiteURL
	if u := s.currentUser(r); u != nil {
		if u.Username != "" {
			who = fmt.Sprintf("%s (@%s · TG %d)", u.DisplayName(), u.Username, u.TelegramID)
		} else {
			who = fmt.Sprintf("%s (TG %d)", u.DisplayName(), u.TelegramID)
		}
	} else if _, ok := s.isAdminAuthenticated(r); ok {
		who = "admin"
	} else {
		who = "invitado"
	}
	when = time.Now().Format("02/01/2006 15:04")
	return siteURL, who, when, what
}

func (s *Server) handleLibro(w http.ResponseWriter, r *http.Request) {
	asig := r.PathValue("asig")
	var name string
	if err := s.db.SQL().QueryRowContext(r.Context(), `SELECT nombre FROM asignaturas WHERE slug = ?`, asig).Scan(&name); err != nil {
		http.NotFound(w, r)
		return
	}
	rows, err := s.db.SQL().QueryContext(
		r.Context(),
		`SELECT d.codigo, d.titulo, d.html_cache
		 FROM documentos d
		 JOIN asignaturas a ON a.id = d.asignatura_id
		 WHERE a.slug = ? AND d.tipo = 'apunte' AND TRIM(d.markdown) != ''
		 ORDER BY d.codigo ASC`,
		asig,
	)
	var docs []docView
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var c, t, h string
			if err := rows.Scan(&c, &t, &h); err == nil {
				docs = append(docs, docView{Codigo: c, Titulo: t, HTML: template.HTML(content.LinkifyLegalCitations(h, s.getCfg().LeyesAPIURL))})
			}
		}
	}
	printSiteURL, printWho, printWhen, printWhat := s.printMeta(r, "Edición imprimible · "+name)
	s.render(w, "libro.html", struct {
		baseData
		AsignaturaName string
		AsignaturaSlug string
		Docs           []docView
		PrintSiteURL   string
		PrintWho       string
		PrintWhen      string
		PrintWhat      string
	}{
		baseData:       baseData{Title: "Libro — " + name, User: s.currentUser(r), Version: s.version},
		AsignaturaName: name,
		AsignaturaSlug: asig,
		Docs:           docs,
		PrintSiteURL:   printSiteURL,
		PrintWho:       printWho,
		PrintWhen:      printWhen,
		PrintWhat:      printWhat,
	}, http.StatusOK)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	tipo := strings.TrimSpace(r.URL.Query().Get("tipo"))
	asig := strings.TrimSpace(r.URL.Query().Get("asig"))
	type hitView struct {
		search.Hit
		SnippetHTML template.HTML
	}
	var asigs []switcherOption
	if ar, err := s.db.SQL().QueryContext(ctx, `SELECT slug, nombre FROM asignaturas WHERE visible = 1 ORDER BY orden ASC, nombre ASC`); err == nil {
		for ar.Next() {
			var o switcherOption
			if err := ar.Scan(&o.Slug, &o.Label); err == nil {
				asigs = append(asigs, o)
			}
		}
		ar.Close()
	}
	var hits []hitView
	var searchErr string
	if q != "" {
		res, err := search.Search(ctx, s.db, q, asig, tipo, 60)
		if err != nil {
			log.Printf("[search] error for %q: %v", q, err)
			searchErr = "Error ejecutando la búsqueda: " + err.Error()
		}
		for _, h := range res {
			hits = append(hits, hitView{Hit: h, SnippetHTML: template.HTML(h.Snippet)})
		}
	}
	s.render(w, "search.html", struct {
		baseData
		Query string
		Tipo  string
		Asig  string
		Asigs []switcherOption
		Hits  []hitView
		Error string
	}{
		baseData: baseData{Title: "Buscar", User: s.currentUser(r), Version: s.version},
		Query:    q,
		Tipo:     tipo,
		Asig:     asig,
		Asigs:    asigs,
		Hits:     hits,
		Error:    searchErr,
	}, http.StatusOK)
}

func (s *Server) allowLoginAttempt(ip string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	now := time.Now()
	cutoff := now.Add(-5 * time.Minute)
	var kept []time.Time
	for _, ts := range s.attempts[ip] {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= 12 {
		s.attempts[ip] = kept
		return false
	}
	s.attempts[ip] = append(kept, now)
	return true
}
