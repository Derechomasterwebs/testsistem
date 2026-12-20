package web

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/ai"
	"github.com/Derechomasterwebs/testsistem/internal/auth"
	"github.com/Derechomasterwebs/testsistem/internal/config"
	"github.com/Derechomasterwebs/testsistem/internal/content"
	"github.com/Derechomasterwebs/testsistem/internal/db"
	"github.com/Derechomasterwebs/testsistem/internal/importer"
	"github.com/Derechomasterwebs/testsistem/internal/search"
)

func (s *Server) isAdminAuthenticated(r *http.Request) (auth.TokenInfo, bool) {
	if c, err := r.Cookie(auth.AdminCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		info, err := s.admin.Validate(r.Context(), c.Value)
		return info, err == nil
	}
	hdr := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(hdr), "bearer ") {
		info, err := s.admin.Validate(r.Context(), strings.TrimSpace(hdr[7:]))
		return info, err == nil
	}
	return auth.TokenInfo{}, false
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.isAdminAuthenticated(r); !ok {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.isAdminAuthenticated(r); ok {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	s.render(w, "admin_login.html", struct {
		baseData
		Error string
	}{
		baseData: baseData{Title: "Acceso Admin"},
		Error:    r.URL.Query().Get("err"),
	}, http.StatusOK)
}

func (s *Server) handleAdminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.allowLoginAttempt(r.RemoteAddr) {
		http.Redirect(w, r, "/admin/login?err="+url.QueryEscape("Demasiados intentos. Espera unos minutos."), http.StatusSeeOther)
		return
	}
	tok := strings.TrimSpace(r.FormValue("token"))
	info, err := s.admin.Validate(r.Context(), tok)
	if err != nil {
		http.Redirect(w, r, "/admin/login?err="+url.QueryEscape("Token inválido, caducado o revocado."), http.StatusSeeOther)
		return
	}
	secure := s.getCfg().CookieSecureAuto && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
	http.SetCookie(w, &http.Cookie{
		Name:     auth.AdminCookieName,
		Value:    tok,
		Path:     "/admin",
		Expires:  info.ExpiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: auth.AdminCookieName, Value: "", Path: "/admin", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleAdminDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var stats struct {
		Apuntes         int
		Esquemas        int
		Preguntas       int
		PendingUsers    int
		MissingEsquemas int
		MissingTests    int
	}
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM documentos WHERE tipo='apunte'`).Scan(&stats.Apuntes)
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM documentos WHERE tipo='esquema'`).Scan(&stats.Esquemas)
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM test_preguntas`).Scan(&stats.Preguntas)
	_ = s.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE status='pending'`).Scan(&stats.PendingUsers)
	stats.MissingEsquemas, stats.MissingTests = s.ai.CountMissingContent(ctx)

	rows, _ := s.db.SQL().QueryContext(
		ctx,
		`SELECT d.id, a.slug, a.nombre, d.tipo, d.codigo, d.titulo, d.markdown
		 FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id
		 ORDER BY a.orden ASC, a.slug ASC, d.tipo ASC, d.codigo ASC`,
	)
	var docs []docView
	if rows != nil {
		for rows.Next() {
			var d docView
			var md string
			if err := rows.Scan(&d.ID, &d.AsignaturaSlug, &d.AsignaturaName, &d.Tipo, &d.Codigo, &d.Titulo, &md); err == nil {
				d.HasContent = strings.TrimSpace(md) != ""
				if d.HasContent {
					d.WordCount = len(strings.Fields(md))
				}
				docs = append(docs, d)
			}
		}
		rows.Close()
	}

	var edit docView
	if editID, err := strconv.ParseInt(r.URL.Query().Get("edit"), 10, 64); err == nil && editID > 0 {
		_ = s.db.SQL().QueryRowContext(
			ctx,
			`SELECT d.id, a.slug, a.nombre, d.tipo, d.codigo, d.titulo, d.markdown
			 FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id WHERE d.id = ?`,
			editID,
		).Scan(&edit.ID, &edit.AsignaturaSlug, &edit.AsignaturaName, &edit.Tipo, &edit.Codigo, &edit.Titulo, &edit.Markdown)
	}

	users, _ := s.users.ListUsers(ctx)
	providers, _ := s.ai.ListProviders(ctx)
	jobs, _ := s.ai.ListJobs(ctx, 20)
	apuntesConfigJS := importer.ExportApuntesConfigJS(ctx, s.db)

	s.render(w, "admin.html", struct {
		baseData
		Flash           string
		Error           string
		Stats           any
		Edit            docView
		Docs            []docView
		ApuntesConfigJS string
		Users           []auth.User
		Cfg             config.Config
		Providers       []ai.Provider
		Jobs            []ai.Job
	}{
		baseData:        baseData{Title: "Panel Admin", User: s.currentUser(r)},
		Flash:           r.URL.Query().Get("msg"),
		Error:           r.URL.Query().Get("err"),
		Stats:           stats,
		Edit:            edit,
		Docs:            docs,
		ApuntesConfigJS: apuntesConfigJS,
		Users:           users,
		Cfg:             s.getCfg(),
		Providers:       providers,
		Jobs:            jobs,
	}, http.StatusOK)
}

func (s *Server) handleAdminDocSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Accept both multipart (with optional .md upload) and urlencoded forms.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		_ = r.ParseMultipartForm(8 << 20)
	}
	origID, _ := strconv.ParseInt(r.FormValue("orig_doc_id"), 10, 64)
	slug := strings.ToLower(strings.TrimSpace(r.FormValue("asig_slug")))
	nombre := strings.TrimSpace(r.FormValue("asig_nombre"))
	if nombre == "" {
		nombre = slug
	}
	tipo := strings.TrimSpace(r.FormValue("tipo"))
	if tipo != "esquema" {
		tipo = "apunte"
	}
	codigo := strings.TrimSpace(r.FormValue("codigo"))
	titulo := strings.TrimSpace(r.FormValue("titulo"))
	md := r.FormValue("markdown")

	// If a .md file was uploaded alongside the form, use its content.
	if f, hdr, err := r.FormFile("md_file"); err == nil && f != nil {
		defer f.Close()
		b, readErr := io.ReadAll(io.LimitReader(f, 5<<20))
		if readErr == nil && len(b) > 0 {
			md = string(b)
			if titulo == "" {
				titulo = strings.TrimSuffix(hdr.Filename, filepath.Ext(hdr.Filename))
			}
		}
	}

	if slug == "" || codigo == "" || titulo == "" {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Faltan campos obligatorios"), http.StatusSeeOther)
		return
	}
	htmlOut, tocJSON, newHash, err := content.RenderMarkdown(md)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var asigID, docID int64
	var oldHash string
	err = s.db.WithWriteLock(func() error {
		if _, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO asignaturas(slug, nombre, orden, visible) VALUES(?, ?, 50, 1)
			 ON CONFLICT(slug) DO UPDATE SET nombre = CASE WHEN excluded.nombre != excluded.slug THEN excluded.nombre ELSE asignaturas.nombre END`,
			slug, nombre,
		); err != nil {
			return err
		}
		if err := s.db.SQL().QueryRowContext(ctx, `SELECT id FROM asignaturas WHERE slug = ?`, slug).Scan(&asigID); err != nil {
			return err
		}
		// Move / rename existing document if orig_doc_id was provided.
		if origID > 0 {
			_ = s.db.SQL().QueryRowContext(ctx, `SELECT content_hash FROM documentos WHERE id = ?`, origID).Scan(&oldHash)
			if _, err := s.db.SQL().ExecContext(
				ctx,
				`UPDATE documentos SET asignatura_id = ?, tipo = ?, codigo = ?, titulo = ?, markdown = ?, html_cache = ?, toc_json = ?, content_hash = ?, version = version + 1, updated_at = ?, updated_by = 'admin'
				 WHERE id = ?`,
				asigID, tipo, codigo, titulo, md, htmlOut, tocJSON, newHash, now, origID,
			); err != nil {
				return err
			}
			docID = origID
			return nil
		}
		_ = s.db.SQL().QueryRowContext(
			ctx,
			`SELECT id, content_hash FROM documentos WHERE asignatura_id = ? AND tipo = ? AND codigo = ?`,
			asigID, tipo, codigo,
		).Scan(&docID, &oldHash)
		// No history/revisions table writes to keep DB lean.
		if _, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO documentos(asignatura_id, tipo, codigo, titulo, estado, markdown, html_cache, toc_json, content_hash, version, updated_at, updated_by)
			 VALUES(?, ?, ?, ?, 'publicado', ?, ?, ?, ?, 1, ?, 'admin')
			 ON CONFLICT(asignatura_id, tipo, codigo) DO UPDATE SET
			   titulo = excluded.titulo,
			   markdown = excluded.markdown,
			   html_cache = excluded.html_cache,
			   toc_json = excluded.toc_json,
			   content_hash = excluded.content_hash,
			   version = documentos.version + 1,
			   updated_at = excluded.updated_at,
			   updated_by = 'admin'`,
			asigID, tipo, codigo, titulo, md, htmlOut, tocJSON, newHash, now,
		); err != nil {
			return err
		}
		return s.db.SQL().QueryRowContext(ctx, `SELECT id FROM documentos WHERE asignatura_id = ? AND tipo = ? AND codigo = ?`, asigID, tipo, codigo).Scan(&docID)
	})
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	_ = search.ReindexDoc(ctx, s.db, docID, titulo, md, slug, tipo, codigo)

	cfg := s.getCfg()
	if tipo == "apunte" && (r.FormValue("auto_esquema") == "1" || cfg.AIAutoEsquemaOnSave) {
		go func() {
			bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if _, err := s.ai.GenerateEsquema(bg, slug, codigo, false); err != nil {
				log.Printf("[ai] auto-esquema %s/%s: %v", slug, codigo, err)
			}
		}()
	}
	if tipo == "apunte" && (r.FormValue("auto_test") == "1" || (cfg.AIAutoEnabled && oldHash != "" && oldHash != newHash)) {
		go func() {
			bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if _, err := s.ai.ExpandTestBank(bg, slug, codigo, cfg.AIBatchSize, "test_update"); err != nil {
				log.Printf("[ai] auto-test-update %s/%s: %v", slug, codigo, err)
			}
		}()
	}
	if r.FormValue("notify_tg") == "1" || (cfg.TelegramNotifyUpdates && oldHash != newHash) {
		kindLabel := "apunte"
		pathPrefix := "apuntes"
		if tipo == "esquema" {
			kindLabel = "esquema"
			pathPrefix = "esquemas"
		}
		msg := fmt.Sprintf("📚 *Actualización de %s*\n%s\n%s/%s/%s/%s", kindLabel, titulo, cfg.SiteURL, pathPrefix, slug, codigo)
		go s.users.BroadcastApprovedUsers(context.Background(), msg)
	}

	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Documento guardado y reindexado."), http.StatusSeeOther)
}

func (s *Server) handleAdminDocDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if id <= 0 {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("ID inválido"), http.StatusSeeOther)
		return
	}
	_ = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(r.Context(), `DELETE FROM documentos WHERE id = ?`, id)
		return err
	})
	_ = search.DeleteDoc(r.Context(), s.db, id)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Documento eliminado."), http.StatusSeeOther)
}

func (s *Server) handleAdminPreview(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "error leyendo contenido", http.StatusBadRequest)
		return
	}
	htmlOut, _, _, err := content.RenderMarkdown(string(b))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	htmlOut = content.LinkifyLegalCitations(htmlOut, s.getCfg().LeyesAPIURL)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, htmlOut)
}

func (s *Server) handleAdminSyncApuntesConfig(w http.ResponseWriter, r *http.Request) {
	raw := r.FormValue("apuntes_config")
	stats, err := importer.SyncApuntesConfig(r.Context(), s.db, raw)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Estructura aplicada: %d asignaturas, %d temas (%d huecos nuevos, %d existentes conservados).",
		stats.Asignaturas, stats.TemasTotal, stats.Creados, stats.Actualizados)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleAdminDocUploadSlot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Error leyendo archivo"), http.StatusSeeOther)
		return
	}
	docID, _ := strconv.ParseInt(r.FormValue("doc_id"), 10, 64)
	if docID <= 0 {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("ID de tema inválido"), http.StatusSeeOther)
		return
	}
	f, _, err := r.FormFile("md_file")
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Selecciona un archivo .md"), http.StatusSeeOther)
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 5<<20))
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Error leyendo .md"), http.StatusSeeOther)
		return
	}
	md := string(b)
	htmlOut, tocJSON, hash, err := content.RenderMarkdown(md)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	var titulo, slug, tipo, codigo string
	err = s.db.SQL().QueryRowContext(
		ctx,
		`SELECT d.titulo, a.slug, d.tipo, d.codigo FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id WHERE d.id = ?`,
		docID,
	).Scan(&titulo, &slug, &tipo, &codigo)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Tema no encontrado"), http.StatusSeeOther)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_ = s.db.WithWriteLock(func() error {
		_, e := s.db.SQL().ExecContext(
			ctx,
			`UPDATE documentos SET estado='publicado', markdown=?, html_cache=?, toc_json=?, content_hash=?, version=version+1, updated_at=?, updated_by='admin' WHERE id=?`,
			md, htmlOut, tocJSON, hash, now, docID,
		)
		return e
	})
	_ = search.ReindexDoc(ctx, s.db, docID, titulo, md, slug, tipo, codigo)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Archivo .md cargado en "+slug+"/"+codigo), http.StatusSeeOther)
}

func (s *Server) handleAdminUserStatus(w http.ResponseWriter, r *http.Request) {
	uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	status := r.FormValue("status")
	if _, err := s.users.SetStatus(r.Context(), uid, status, "admin-web"); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Estado de usuario actualizado."), http.StatusSeeOther)
}

func (s *Server) handleAdminUserApprover(w http.ResponseWriter, r *http.Request) {
	uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	enable := r.FormValue("enable") == "1"
	if err := s.users.SetCanApprove(r.Context(), uid, enable); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Permiso de aprobador Telegram actualizado."), http.StatusSeeOther)
}

func (s *Server) handleAdminUserRevokeSessions(w http.ResponseWriter, r *http.Request) {
	uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
	if err := s.users.RevokeUserSessions(r.Context(), uid); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Sesiones cerradas para el usuario."), http.StatusSeeOther)
}

func (s *Server) handleAdminConfigSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if v := strings.TrimSpace(r.FormValue("site_url")); v != "" {
		_ = s.db.SetConfig(ctx, "site_url", strings.TrimRight(v, "/"))
	}
	if v := strings.TrimSpace(r.FormValue("telegram_bot_token")); v != "" {
		_ = s.db.SetConfig(ctx, "telegram_bot_token", v)
	}
	_ = s.db.SetConfig(ctx, "telegram_bot_username", strings.TrimPrefix(strings.TrimSpace(r.FormValue("telegram_bot_username")), "@"))
	_ = s.db.SetConfig(ctx, "leyes_api_url", strings.TrimSpace(r.FormValue("leyes_api_url")))
	if r.FormValue("telegram_notify_updates") == "1" {
		_ = s.db.SetConfig(ctx, "telegram_notify_updates", "true")
	} else {
		_ = s.db.SetConfig(ctx, "telegram_notify_updates", "false")
	}
	if r.FormValue("ai_auto_enabled") == "1" {
		_ = s.db.SetConfig(ctx, "ai_auto_enabled", "true")
	} else {
		_ = s.db.SetConfig(ctx, "ai_auto_enabled", "false")
	}
	if r.FormValue("ai_auto_esquema_on_save") == "1" {
		_ = s.db.SetConfig(ctx, "ai_auto_esquema_on_save", "true")
	} else {
		_ = s.db.SetConfig(ctx, "ai_auto_esquema_on_save", "false")
	}
	if r.FormValue("ai_cron_enabled") == "1" {
		_ = s.db.SetConfig(ctx, "ai_cron_enabled", "true")
	} else {
		_ = s.db.SetConfig(ctx, "ai_cron_enabled", "false")
	}
	if v := strings.TrimSpace(r.FormValue("ai_cron_interval")); v != "" {
		_ = s.db.SetConfig(ctx, "ai_cron_interval", v)
	}
	if v := strings.TrimSpace(r.FormValue("ai_cron_batch_max")); v != "" {
		_ = s.db.SetConfig(ctx, "ai_cron_batch_max", v)
	}
	_ = s.db.SetConfig(ctx, "ai_expand_threshold", strings.TrimSpace(r.FormValue("ai_expand_threshold")))
	_ = s.db.SetConfig(ctx, "ai_batch_size", strings.TrimSpace(r.FormValue("ai_batch_size")))
	s.ReloadConfig(ctx)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Configuración guardada."), http.StatusSeeOther)
}

func (s *Server) handleAdminRunAISweep(w http.ResponseWriter, r *http.Request) {
	cfg := s.getCfg()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		esq, tst, err := s.ai.RunMissingContentSweep(ctx, cfg.AIBatchSize, cfg.AICronBatchMax)
		if err != nil {
			log.Printf("[ai-sweep] manual error: %v", err)
		} else {
			log.Printf("[ai-sweep] manual OK: %d esquemas, %d tests", esq, tst)
		}
	}()
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("Revisión lanzada en segundo plano (máx. %d elementos faltantes). Revisa la tabla de trabajos recientes.", cfg.AICronBatchMax)), http.StatusSeeOther)
}

func (s *Server) handleAdminProviderAdd(w http.ResponseWriter, r *http.Request) {
	p := ai.Provider{
		Name:       r.FormValue("name"),
		BaseURL:    r.FormValue("base_url"),
		APIKey:     r.FormValue("api_key"),
		Model:      r.FormValue("model"),
		Priority:   atoiDefault(r.FormValue("priority"), 10),
		DailyLimit: atoiDefault(r.FormValue("daily_limit"), 100),
		Enabled:    true,
	}
	if err := s.ai.SaveProvider(r.Context(), p); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Proveedor IA añadido."), http.StatusSeeOther)
}

func (s *Server) handleAdminProviderDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	_ = s.ai.DeleteProvider(r.Context(), id)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape("Proveedor IA eliminado."), http.StatusSeeOther)
}

func (s *Server) handleAdminGenerateEsquema(w http.ResponseWriter, r *http.Request) {
	asig := r.FormValue("asig")
	codigo := r.FormValue("codigo")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = s.ai.GenerateEsquema(ctx, asig, codigo, true)
	}()
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("Generando esquema IA para %s/%s en segundo plano.", asig, codigo)), http.StatusSeeOther)
}

func (s *Server) handleAdminGenerateTest(w http.ResponseWriter, r *http.Request) {
	asig := r.FormValue("asig")
	codigo := r.FormValue("codigo")
	batch := s.getCfg().AIBatchSize
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = s.ai.ExpandTestBank(ctx, asig, codigo, batch, "test_expand")
	}()
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("Ampliando test IA (+%d) para %s/%s en segundo plano.", batch, asig, codigo)), http.StatusSeeOther)
}

func (s *Server) handleAdminImportGitHub(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.FormValue("repo"))
	branch := strings.TrimSpace(r.FormValue("branch"))
	token := strings.TrimSpace(r.FormValue("token"))
	stats, err := importer.ImportFromGitHub(r.Context(), s.db, repo, branch, token)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Importación OK: %d apuntes, %d esquemas, %d bancos (%d preguntas nuevas).", stats.Apuntes, stats.Esquemas, stats.BancosTest, stats.Preguntas)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleAdminReindex(w http.ResponseWriter, r *http.Request) {
	n, err := search.RebuildAll(r.Context(), s.db)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("Índice FTS5 reconstruido (%d documentos).", n)), http.StatusSeeOther)
}

// handleAdminBackupDownload creates a hot SQLite snapshot and streams it
// ultra-compressed (gzip BestCompression) as a portable .raw file.
func (s *Server) handleAdminBackupDownload(w http.ResponseWriter, r *http.Request) {
	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("testserver-snap-%d.db", time.Now().UnixNano()))
	defer os.Remove(tmpFile)

	if err := s.db.Backup(r.Context(), tmpFile); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Error creando copia: "+err.Error()), http.StatusSeeOther)
		return
	}
	f, err := os.Open(tmpFile)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	defer f.Close()

	filename := fmt.Sprintf("testserver-backup-%s.raw", time.Now().UTC().Format("20060102-1504"))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	gw, _ := gzip.NewWriterLevel(w, gzip.BestCompression)
	defer gw.Close()
	_, _ = io.Copy(gw, f)
}

// handleAdminBackupRestore accepts a .raw gzip-compressed SQLite backup
// previously downloaded from /admin/backup/download and imports its tables.
func (s *Server) handleAdminBackupRestore(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Archivo demasiado grande o inválido"), http.StatusSeeOther)
		return
	}
	file, _, err := r.FormFile("backup_raw")
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Selecciona un archivo .raw"), http.StatusSeeOther)
		return
	}
	defer file.Close()

	gzr, err := gzip.NewReader(file)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("El archivo .raw no es un backup gzip válido"), http.StatusSeeOther)
		return
	}
	defer gzr.Close()

	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("testserver-restore-%d.db", time.Now().UnixNano()))
	defer os.Remove(tmpFile)
	out, err := os.Create(tmpFile)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := io.Copy(out, io.LimitReader(gzr, 256<<20)); err != nil {
		out.Close()
		http.Redirect(w, r, "/admin?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	out.Close()

	// Validate SQLite magic header
	hdr := make([]byte, 16)
	if vf, err := os.Open(tmpFile); err == nil {
		_, _ = io.ReadFull(vf, hdr)
		vf.Close()
	}
	if string(hdr) != "SQLite format 3\x00" {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("El archivo descomprimido no es una base SQLite válida"), http.StatusSeeOther)
		return
	}

	srcDB, err := db.Open(tmpFile)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Error abriendo backup: "+err.Error()), http.StatusSeeOther)
		return
	}
	defer srcDB.Close()

	tables := []string{
		"app_config",
		"asignaturas",
		"documentos",
		"test_bancos",
		"test_preguntas",
		"users",
		"user_test_attempts",
		"user_read_progress",
		"ai_providers",
	}
	ctx := r.Context()
	if err := s.db.WithWriteLock(func() error {
		_, _ = s.db.SQL().ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
		defer s.db.SQL().ExecContext(ctx, `PRAGMA foreign_keys = ON`)
		if _, err := s.db.SQL().ExecContext(ctx, `ATTACH DATABASE ? AS restore_src`, tmpFile); err != nil {
			return err
		}
		defer s.db.SQL().ExecContext(ctx, `DETACH DATABASE restore_src`)
		for _, tbl := range tables {
			if _, err := s.db.SQL().ExecContext(ctx, `DELETE FROM `+tbl); err != nil {
				return err
			}
			_, _ = s.db.SQL().ExecContext(ctx, `INSERT INTO `+tbl+` SELECT * FROM restore_src.`+tbl)
		}
		return nil
	}); err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("Error restaurando backup: "+err.Error()), http.StatusSeeOther)
		return
	}
	n, _ := search.RebuildAll(ctx, s.db)
	s.ReloadConfig(ctx)
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("Backup .raw restaurado correctamente (%d documentos reindexados).", n)), http.StatusSeeOther)
}
