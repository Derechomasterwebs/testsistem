package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

// TOCItem represents a heading entry extracted from Markdown for fast sidebar navigation.
type TOCItem struct {
	Level int    `json:"level"`
	ID    string `json:"id"`
	Text  string `json:"text"`
}

var mdEngine = goldmark.New(
	goldmark.WithExtensions(
		extension.GFM,
		extension.Table,
		extension.Strikethrough,
	),
	goldmark.WithParserOptions(
		parser.WithAutoHeadingID(),
	),
	goldmark.WithRendererOptions(
		html.WithHardWraps(),
		html.WithUnsafe(),
	),
)

var (
	reHeadingLine = regexp.MustCompile(`^(#{2,4})\s+(.+?)\s*$`)
	reHTMLTags    = regexp.MustCompile(`<[^>]+>`)
)

// RenderMarkdown converts Markdown to HTML on the server and returns the HTML,
// JSON-encoded table of contents, and a SHA-256 content hash for change tracking.
func RenderMarkdown(md string) (htmlOut string, tocJSON string, contentHash string, err error) {
	var buf bytes.Buffer
	if err := mdEngine.Convert([]byte(md), &buf); err != nil {
		return "", "[]", "", fmt.Errorf("render markdown: %w", err)
	}
	toc := ExtractTOC(md)
	tb, _ := json.Marshal(toc)
	return buf.String(), string(tb), ContentHash(md), nil
}

// ContentHash computes a short SHA-256 digest of normalized Markdown content.
func ContentHash(s string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

// ExtractTOC parses H2–H4 Markdown headings outside fenced code blocks.
func ExtractTOC(md string) []TOCItem {
	var items []TOCItem
	inFence := false
	seen := make(map[string]int)

	for _, line := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		m := reHeadingLine.FindStringSubmatch(trim)
		if m == nil {
			continue
		}
		level := len(m[1])
		text := strings.TrimSpace(reHTMLTags.ReplaceAllString(m[2], ""))
		text = strings.Trim(text, "*_`")
		if text == "" {
			continue
		}
		id := slugify(text)
		if c := seen[id]; c > 0 {
			seen[id] = c + 1
			id = fmt.Sprintf("%s-%d", id, c)
		} else {
			seen[id] = 1
		}
		items = append(items, TOCItem{Level: level, ID: id, Text: text})
	}
	return items
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
