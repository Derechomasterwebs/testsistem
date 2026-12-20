package web

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/Derechomasterwebs/testsistem/internal/content"
	"github.com/Derechomasterwebs/testsistem/internal/pdf"
)

func (s *Server) handleAPIPDFEnqueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind   string `json:"kind"`   // doc | libro
		Tipo   string `json:"tipo"`   // apunte | esquema
		Asig   string `json:"asig"`
		Codigo string `json:"codigo"`
		SendTG bool   `json:"send_tg"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Asig) == "" {
		http.Error(w, "solicitud inválida", http.StatusBadRequest)
		return
	}
	u := s.currentUser(r)
	var userID, tgID int64
	if u != nil {
		userID = u.ID
		tgID = u.TelegramID
	}
	if req.SendTG && tgID == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "Debes iniciar sesión con Telegram para recibir el PDF en tu chat."})
		return
	}

	ctx := r.Context()
	var htmlDoc, filename, caption string

	if req.Kind == "libro" {
		var name string
		if err := s.db.SQL().QueryRowContext(ctx, `SELECT nombre FROM asignaturas WHERE slug = ?`, req.Asig).Scan(&name); err != nil {
			http.NotFound(w, r)
			return
		}
		rows, err := s.db.SQL().QueryContext(
			ctx,
			`SELECT d.codigo, d.titulo, d.html_cache
			 FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id
			 WHERE a.slug = ? AND d.tipo = 'apunte' AND TRIM(d.markdown) != ''
			 ORDER BY d.codigo ASC`,
			req.Asig,
		)
		if err != nil {
			http.Error(w, "error cargando libro", http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var docs []pdfDocItem
		for rows.Next() {
			var c, t, h string
			if err := rows.Scan(&c, &t, &h); err == nil {
				docs = append(docs, pdfDocItem{Codigo: c, Titulo: t, HTML: content.LinkifyLegalCitations(h, s.getCfg().LeyesAPIURL)})
			}
		}
		siteURL, who, when, what := s.printMeta(r, "Edición imprimible · "+name)
		htmlDoc = buildEditorialPDFHTML(name, docs, true, siteURL, who, when, what)
		filename = "libro-" + req.Asig + ".pdf"
		caption = fmt.Sprintf("📚 Libro: %s (%d temas)\n%s", name, len(docs), siteURL)
	} else {
		tipo := req.Tipo
		if tipo != "esquema" {
			tipo = "apunte"
		}
		var asigName, titulo, htmlBody string
		err := s.db.SQL().QueryRowContext(
			ctx,
			`SELECT a.nombre, d.titulo, d.html_cache
			 FROM documentos d JOIN asignaturas a ON a.id = d.asignatura_id
			 WHERE a.slug = ? AND d.tipo = ? AND d.codigo = ?`,
			req.Asig, tipo, req.Codigo,
		).Scan(&asigName, &titulo, &htmlBody)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		siteURL, who, when, what := s.printMeta(r, fmt.Sprintf("%s · %s (%s)", asigName, req.Codigo, tipo))
		item := pdfDocItem{Codigo: req.Codigo, Titulo: titulo, HTML: content.LinkifyLegalCitations(htmlBody, s.getCfg().LeyesAPIURL)}
		htmlDoc = buildEditorialPDFHTML(asigName, []pdfDocItem{item}, false, siteURL, who, when, what)
		filename = fmt.Sprintf("%s-%s-%s.pdf", req.Asig, req.Codigo, tipo)
		caption = fmt.Sprintf("📄 %s\n%s", titulo, siteURL)
	}

	job, err := s.pdfQueue.Enqueue(userID, tgID, filename, caption, htmlDoc, req.SendTG)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"job_id": job.ID, "status": job.Status})
}

func (s *Server) handleAPIPDFStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	j, ok := s.pdfQueue.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.canAccessPDFJob(r, j) {
		http.Error(w, "no autorizado", http.StatusForbidden)
		return
	}
	resp := map[string]any{
		"id":      j.ID,
		"status":  j.Status,
		"sent_tg": j.SentTG,
		"error":   j.Error,
	}
	if j.Status == pdf.StatusDone {
		resp["download_url"] = "/api/v1/pdf/download/" + j.ID
		resp["filename"] = j.Filename
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleAPIPDFDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	j, ok := s.pdfQueue.Get(id)
	if !ok || j.Status != pdf.StatusDone || j.FilePath == "" {
		http.NotFound(w, r)
		return
	}
	if !s.canAccessPDFJob(r, j) {
		http.Error(w, "no autorizado", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, j.Filename))
	http.ServeFile(w, r, j.FilePath)
}

func (s *Server) canAccessPDFJob(r *http.Request, j pdf.Job) bool {
	if u := s.currentUser(r); u != nil && u.ID == j.UserID {
		return true
	}
	if _, ok := s.isAdminAuthenticated(r); ok && j.UserID == 0 {
		return true
	}
	return false
}

type pdfDocItem struct {
	Codigo string
	Titulo string
	HTML   string
}

func buildEditorialPDFHTML(asigName string, docs []pdfDocItem, isBook bool, siteURL, who, when, what string) string {
	escAsig := html.EscapeString(asigName)
	escURL := html.EscapeString(siteURL)
	escWho := html.EscapeString(who)
	escWhen := html.EscapeString(when)
	escWhat := html.EscapeString(what)

	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html lang="es"><head><meta charset="utf-8"><title>` + escAsig + `</title><style>`)
	fmt.Fprintf(&b, `
@page {
  size: A4 portrait;
  margin: 2.2cm 2.1cm 2.2cm 2.1cm;
  @top-left { content: "%s"; font-family: Georgia, "Times New Roman", serif; font-size: 7.5pt; font-variant: small-caps; color: #64748b; border-bottom: 0.4pt solid #cbd5e1; padding-bottom: 4pt; }
  @top-right { content: "%s"; font-family: Georgia, "Times New Roman", serif; font-size: 7pt; color: #94a3b8; border-bottom: 0.4pt solid #cbd5e1; padding-bottom: 4pt; }
  @bottom-left { content: "%s · %s · %s"; font-family: Georgia, "Times New Roman", serif; font-size: 6.5pt; color: #94a3b8; border-top: 0.4pt solid #e2e8f0; padding-top: 4pt; }
  @bottom-right { content: "Pág. " counter(page) " / " counter(pages); font-family: Georgia, "Times New Roman", serif; font-size: 7.5pt; color: #64748b; border-top: 0.4pt solid #e2e8f0; padding-top: 4pt; }
}
body { font-family: Georgia, "EB Garamond", "Times New Roman", serif; font-size: 10.5pt; line-height: 1.55; color: #111827; margin: 0; }
h1 { font-size: 17pt; line-height: 1.25; color: #0f172a; border-bottom: 1pt solid #94a3b8; padding-bottom: 6pt; margin: 0 0 12pt; }
h2 { font-size: 13pt; line-height: 1.3; color: #0f172a; margin: 16pt 0 6pt; page-break-after: avoid; }
h3 { font-size: 11pt; color: #1e293b; margin: 12pt 0 4pt; page-break-after: avoid; }
p, li, blockquote { text-align: justify; hyphens: auto; margin: 0 0 8pt; }
ul, ol { padding-left: 18pt; margin: 4pt 0 8pt; }
table { width: 100%%; border-collapse: collapse; font-size: 9pt; margin: 10pt 0; }
th, td { border: 0.5pt solid #cbd5e1; padding: 5pt 7pt; text-align: left; vertical-align: top; }
th { background: #f1f5f9; font-weight: bold; }
pre { background: #f8fafc; border: 0.5pt solid #cbd5e1; border-radius: 4pt; padding: 8pt 10pt; font-size: 8pt; line-height: 1.3; white-space: pre-wrap; text-align: left; }
blockquote { border-left: 2.5pt solid #64748b; background: #f8fafc; padding: 6pt 10pt; color: #334155; }
a { color: #1e293b; text-decoration: none; }
.cover { text-align: center; padding-top: 22vh; page-break-after: always; }
.rule { width: 140pt; height: 0.8pt; background: #64748b; margin: 18pt auto; }
.kicker { font-size: 9pt; text-transform: uppercase; letter-spacing: 1.5pt; color: #64748b; }
.cover h1 { font-size: 26pt; border: 0; margin: 14pt 0 8pt; }
.toc { page-break-after: always; }
.toc ol { line-height: 1.8; }
.chapter { page-break-before: always; }
.chapter-label { font-size: 8pt; text-transform: uppercase; letter-spacing: 1pt; color: #64748b; margin-bottom: 4pt; }
.colophon { margin-top: 24pt; padding-top: 6pt; border-top: 0.4pt solid #e2e8f0; font-size: 6.5pt; color: #94a3b8; text-align: center; }
`, cssEsc(asigName), cssEsc(siteURL), cssEsc(what), cssEsc(when), cssEsc(who))
	if isBook {
		b.WriteString(`@page :first { @top-left { content: none; } @top-right { content: none; } @bottom-left { content: none; } @bottom-right { content: none; } }`)
	}
	b.WriteString(`</style></head><body>`)

	if isBook {
		fmt.Fprintf(&b, `<section class="cover"><div class="rule"></div><div class="kicker">Edición Jurídica · Apuntes Consolidados</div><h1>%s</h1><div>%d temas · %s</div><div class="rule"></div><div style="font-size:8.5pt;color:#64748b;">%s<br>%s</div></section>`,
			escAsig, len(docs), escURL, escWhen, escWho)
		b.WriteString(`<section class="toc"><h1>Índice de contenidos</h1><ol>`)
		for _, d := range docs {
			fmt.Fprintf(&b, `<li>%s</li>`, html.EscapeString(d.Titulo))
		}
		b.WriteString(`</ol></section>`)
	}

	for i, d := range docs {
		cls := ""
		if isBook {
			cls = ` class="chapter"`
		} else if i > 0 {
			cls = ` class="chapter"`
		}
		fmt.Fprintf(&b, `<section%s>`, cls)
		if isBook {
			fmt.Fprintf(&b, `<div class="chapter-label">Tema %s</div>`, html.EscapeString(d.Codigo))
		}
		if !strings.Contains(strings.ToLower(d.HTML), "<h1") {
			fmt.Fprintf(&b, `<h1>%s</h1>`, html.EscapeString(d.Titulo))
		}
		b.WriteString(d.HTML)
		b.WriteString(`</section>`)
	}

	fmt.Fprintf(&b, `<footer class="colophon">%s · %s · %s · %s</footer></body></html>`, escWhat, escURL, escWhen, escWho)
	return b.String()
}

func cssEsc(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ", "\r", " ")
	return r.Replace(s)
}
