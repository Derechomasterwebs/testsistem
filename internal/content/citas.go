package content

import (
	"fmt"
	"regexp"
	"strings"
)

// knownLaws maps normalized Spanish statutory abbreviations to leyessistema BOE IDs.
// It only generates outbound links to LEYES_API_URL without modifying leyessistema.
var knownLaws = map[string]string{
	"cc":     "BOE-A-1889-4763", // Código Civil
	"cp":     "BOE-A-1995-25444", // Código Penal
	"lec":    "BOE-A-2000-323",  // Ley de Enjuiciamiento Civil
	"lecrim": "BOE-A-1882-6036", // Ley de Enjuiciamiento Criminal
	"ce":     "BOE-A-1978-31229", // Constitución Española
	"lopj":   "BOE-A-1985-12666", // Ley Orgánica del Poder Judicial
	"lph":    "BOE-A-1960-10906", // Ley de Propiedad Horizontal
	"lh":     "BOE-A-1946-2453",  // Ley Hipotecaria
	"lau":    "BOE-A-1994-26003", // Ley de Arrendamientos Urbanos
	"lrjs":   "BOE-A-2015-10566", // LRJSP
	"lpac":   "BOE-A-2015-10565", // LPACAP
	"et":     "BOE-A-2015-11430", // Estatuto de los Trabajadores
	"trlgdcu": "BOE-A-2007-20555", // TRLGDCU
	"ccom":   "BOE-A-1885-6627",  // Código de Comercio
	"lsc":    "BOE-A-2010-10544", // Ley de Sociedades de Capital
}

var reLawCitation = regexp.MustCompile(`\b(?:art(?:ículo|iculo|\.)?\s*(\d{1,4})(?:\s*(?:bis|ter|quáter|quater))?(?:\.\d+)*\s+(?:del\s+|de la\s+)?)(CC|CP|LECrim|LEC|CE|LOPJ|LPH|LH|LAU|LPAC|LRJSP|ET|TRLGDCU|CCom|LSC)\b`)

// LinkifyLegalCitations wraps common Spanish statutory article citations in
// lightweight links pointing directly to leyessistema (LEYES_API_URL).
// Existing <a> tags and <code>/<pre> blocks are left untouched.
func LinkifyLegalCitations(htmlIn, leyesBaseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(leyesBaseURL), "/")
	if base == "" || htmlIn == "" {
		return htmlIn
	}
	// Split HTML into tags and text segments to avoid modifying attributes or code blocks.
	var out strings.Builder
	inCode := 0
	inAnchor := 0
	i := 0
	for i < len(htmlIn) {
		lt := strings.IndexByte(htmlIn[i:], '<')
		if lt < 0 {
			chunk := htmlIn[i:]
			if inCode == 0 && inAnchor == 0 {
				chunk = replaceCitations(chunk, base)
			}
			out.WriteString(chunk)
			break
		}
		if lt > 0 {
			chunk := htmlIn[i : i+lt]
			if inCode == 0 && inAnchor == 0 {
				chunk = replaceCitations(chunk, base)
			}
			out.WriteString(chunk)
			i += lt
		}
		gt := strings.IndexByte(htmlIn[i:], '>')
		if gt < 0 {
			out.WriteString(htmlIn[i:])
			break
		}
		tag := htmlIn[i : i+gt+1]
		low := strings.ToLower(tag)
		switch {
		case strings.HasPrefix(low, "<code") || strings.HasPrefix(low, "<pre"):
			inCode++
		case strings.HasPrefix(low, "</code") || strings.HasPrefix(low, "</pre"):
			if inCode > 0 {
				inCode--
			}
		case strings.HasPrefix(low, "<a "):
			inAnchor++
		case strings.HasPrefix(low, "</a"):
			if inAnchor > 0 {
				inAnchor--
			}
		}
		out.WriteString(tag)
		i += gt + 1
	}
	return out.String()
}

func replaceCitations(text, base string) string {
	return reLawCitation.ReplaceAllStringFunc(text, func(match string) string {
		sub := reLawCitation.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		artNum := sub[1]
		abbr := strings.ToLower(sub[2])
		if abbr == "lrjsp" {
			abbr = "lrjs"
		}
		idBoe, ok := knownLaws[abbr]
		if !ok {
			return match
		}
		href := fmt.Sprintf("%s/l/%s#art=art-%s", base, idBoe, artNum)
		return fmt.Sprintf(`<a class="cite-link" href="%s" target="_blank" rel="noopener">%s</a>`, href, match)
	})
}
