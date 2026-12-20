package pdf

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	StatusQueued     = "queued"
	StatusProcessing = "processing"
	StatusDone       = "done"
	StatusError      = "error"
)

// Job represents an asynchronous server-side HTML -> PDF rendering job.
type Job struct {
	ID         string    `json:"id"`
	UserID     int64     `json:"-"`
	TelegramID int64     `json:"-"`
	Filename   string    `json:"filename"`
	Caption    string    `json:"-"`
	HTML       string    `json:"-"`
	SendTG     bool      `json:"send_tg"`
	SentTG     bool      `json:"sent_tg"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	FilePath   string    `json:"-"`
	CreatedAt  time.Time `json:"created_at"`
}

// SendDocFunc delivers a generated PDF file to the requesting user's Telegram chat.
type SendDocFunc func(ctx context.Context, chatID int64, filePath, filename, caption string) error

// Queue serializes PDF rendering jobs in the background so small servers never choke.
type Queue struct {
	dir     string
	sendDoc SendDocFunc
	mu      sync.RWMutex
	jobs    map[string]*Job
	ch      chan string
}

func NewQueue(cacheDir string, sendDoc SendDocFunc) *Queue {
	_ = os.MkdirAll(cacheDir, 0o750)
	return &Queue{
		dir:     cacheDir,
		sendDoc: sendDoc,
		jobs:    make(map[string]*Job),
		ch:      make(chan string, 64),
	}
}

func (q *Queue) Start(ctx context.Context) {
	go q.worker(ctx)
	go q.cleanupLoop(ctx)
}

func (q *Queue) Enqueue(userID, telegramID int64, filename, caption, htmlDoc string, sendTG bool) (Job, error) {
	if strings.TrimSpace(htmlDoc) == "" {
		return Job{}, errors.New("documento vacío")
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	id := hex.EncodeToString(idBytes)
	safeName := sanitizeFilename(filename)
	if !strings.HasSuffix(strings.ToLower(safeName), ".pdf") {
		safeName += ".pdf"
	}
	job := &Job{
		ID:         id,
		UserID:     userID,
		TelegramID: telegramID,
		Filename:   safeName,
		Caption:    caption,
		HTML:       htmlDoc,
		SendTG:     sendTG,
		Status:     StatusQueued,
		CreatedAt:  time.Now().UTC(),
	}
	q.mu.Lock()
	q.jobs[id] = job
	q.mu.Unlock()

	select {
	case q.ch <- id:
		return *job, nil
	default:
		q.mu.Lock()
		job.Status = StatusError
		job.Error = "la cola de PDFs está llena, inténtalo en unos segundos"
		q.mu.Unlock()
		return *job, errors.New(job.Error)
	}
}

func (q *Queue) Get(id string) (Job, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	j, ok := q.jobs[id]
	if !ok {
		return Job{}, false
	}
	cp := *j
	cp.HTML = ""
	return cp, true
}

func (q *Queue) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-q.ch:
			q.process(ctx, id)
		}
	}
}

func (q *Queue) process(ctx context.Context, id string) {
	q.mu.Lock()
	j, ok := q.jobs[id]
	if !ok {
		q.mu.Unlock()
		return
	}
	j.Status = StatusProcessing
	htmlDoc := j.HTML
	j.HTML = "" // free memory immediately
	filename := j.Filename
	sendTG := j.SendTG
	tgID := j.TelegramID
	caption := j.Caption
	q.mu.Unlock()

	htmlPath := filepath.Join(q.dir, id+".html")
	pdfPath := filepath.Join(q.dir, id+".pdf")
	if err := os.WriteFile(htmlPath, []byte(htmlDoc), 0o600); err != nil {
		q.fail(id, "error escribiendo HTML temporal: "+err.Error())
		return
	}
	defer os.Remove(htmlPath)

	renderCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := renderHTMLToPDF(renderCtx, htmlPath, pdfPath); err != nil {
		q.fail(id, err.Error())
		return
	}

	sent := false
	if sendTG && tgID > 0 && q.sendDoc != nil {
		if err := q.sendDoc(renderCtx, tgID, pdfPath, filename, caption); err != nil {
			log.Printf("[pdf] error enviando a Telegram (%d): %v", tgID, err)
			q.mu.Lock()
			j.Error = "PDF listo, pero no se pudo enviar por Telegram: " + err.Error()
			q.mu.Unlock()
		} else {
			sent = true
		}
	}

	q.mu.Lock()
	j.FilePath = pdfPath
	j.SentTG = sent
	j.Status = StatusDone
	q.mu.Unlock()
}

func (q *Queue) fail(id, msg string) {
	q.mu.Lock()
	if j, ok := q.jobs[id]; ok {
		j.Status = StatusError
		j.Error = msg
	}
	q.mu.Unlock()
	log.Printf("[pdf] job %s failed: %s", id, msg)
}

func (q *Queue) cleanupLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cutoff := time.Now().UTC().Add(-2 * time.Hour)
			q.mu.Lock()
			for id, j := range q.jobs {
				if j.CreatedAt.Before(cutoff) {
					if j.FilePath != "" {
						_ = os.Remove(j.FilePath)
					}
					delete(q.jobs, id)
				}
			}
			q.mu.Unlock()
		}
	}
}

func renderHTMLToPDF(ctx context.Context, htmlPath, pdfPath string) error {
	// 1. Prefer WeasyPrint (best CSS @page editorial support)
	if bin, err := exec.LookPath("weasyprint"); err == nil {
		out, err := exec.CommandContext(ctx, bin, htmlPath, pdfPath).CombinedOutput()
		if err == nil {
			return nil
		}
		return fmt.Errorf("weasyprint error: %s", strings.TrimSpace(string(out)))
	}
	// 2. Fallback: wkhtmltopdf
	if bin, err := exec.LookPath("wkhtmltopdf"); err == nil {
		out, err := exec.CommandContext(ctx, bin, "--enable-local-file-access", "--page-size", "A4", htmlPath, pdfPath).CombinedOutput()
		if err == nil {
			return nil
		}
		return fmt.Errorf("wkhtmltopdf error: %s", strings.TrimSpace(string(out)))
	}
	// 3. Fallback: headless chromium / google-chrome
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if bin, err := exec.LookPath(name); err == nil {
			out, err := exec.CommandContext(ctx, bin, "--headless", "--disable-gpu", "--no-sandbox", "--print-to-pdf="+pdfPath, "file://"+htmlPath).CombinedOutput()
			if err == nil {
				return nil
			}
			return fmt.Errorf("%s error: %s", name, strings.TrimSpace(string(out)))
		}
	}
	return errors.New("el servidor no tiene instalado weasyprint (instala con: sudo apt install -y weasyprint)")
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "documento.pdf"
	}
	return out
}
