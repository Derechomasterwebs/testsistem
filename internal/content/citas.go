package content

import (
	"fmt"
	"regexp"
	"strings"
)

// knownLaws maps normalized Spanish statutory abbreviations and full names to leyessistema BOE IDs.
// It only generates outbound links to LEYES_API_URL without modifying leyessistema.
var knownLaws = map[string]string{
	"cc":                               "BOE-A-1889-4763",
	"código civil":                     "BOE-A-1889-4763",
	"codigo civil":                     "BOE-A-1889-4763",
	"cp":                               "BOE-A-1995-25444",
	"código penal":                     "BOE-A-1995-25444",
	"codigo penal":                     "BOE-A-1995-25444",
	"lec":                              "BOE-A-2000-323",
	"ley de enjuiciamiento civil":      "BOE-A-2000-323",
	"lecrim":                           "BOE-A-1882-6036",
	"ley de enjuiciamiento criminal":   "BOE-A-1882-6036",
	"ce":                               "BOE-A-1978-31229",
	"constitución española":            "BOE-A-1978-31229",
	"constitucion espanola":            "BOE-A-1978-31229",
	"lopj":                             "BOE-A-1985-12666",
	"ley orgánica del poder judicial":  "BOE-A-1985-12666",
	"ley organica del poder judicial":  "BOE-A-1985-12666",
	"lph":                              "BOE-A-1960-10906",
	"ley de propiedad horizontal":      "BOE-A-1960-10906",
	"lh":                               "BOE-A-1946-2453",
	"ley hipotecaria":                  "BOE-A-1946-2453",
	"lau":                              "BOE-A-1994-26003",
	"ley de arrendamientos urbanos":    "BOE-A-1994-26003",
	"lrjsp":                            "BOE-A-2015-10566",
	"lrjs":                             "BOE-A-2015-10566",
	"lpac":                             "BOE-A-2015-10565",
	"lpacap":                           "BOE-A-2015-10565",
	"et":                               "BOE-A-2015-11430",
	"estatuto de los trabajadores":     "BOE-A-2015-11430",
	"trlgdcu":                          "BOE-A-2007-20555",
	"ccom":                             "BOE-A-1885-6627",
	"código de comercio":               "BOE-A-1885-6627",
	"codigo de comercio":               "BOE-A-1885-6627",
	"lsc":                              "BOE-A-2010-10544",
	"ley de sociedades de capital":     "BOE-A-2010-10544",
}

var reLawCitation = regexp.MustCompile(`(?i)\b(?:art(?:ículo|iculo|\.)?\s*(\d{1,4})(?:\s*(?:bis|ter|quáter|quater))?(?:\.\d+)*\s+(?:del\s+|de la\s+)?)(Código Civil|Codigo Civil|Código Penal|Codigo Penal|Ley de Enjuiciamiento Criminal|Ley de Enjuiciamiento Civil|Constitución Española|Constitucion Espanola|Ley Orgánica del Poder Judicial|Ley Organica del Poder Judicial|Ley de Propiedad Horizontal|Ley Hipotecaria|Ley de Arrendamientos Urbanos|Estatuto de los Trabajadores|Código de Comercio|Codigo de Comercio|Ley de Sociedades de Capital|LECrim|LEC|LOPJ|LPH|LAU|LRJSP|LRJS|LPACAP|LPAC|TRLGDCU|CCom|LSC|CC|CP|CE|LH|ET)\b`)

// LinkifyLegalCitations wraps common Spanish statutory article citations
// (both abbreviations and full names) in links to leyessistema (LEYES_API_URL).
func LinkifyLegalCitations(htmlIn, leyesBaseURL string) string {
	out, _ := LinkifyLegalCitationsWithCount(htmlIn, leyesBaseURL)
	return out
}

// LinkifyLegalCitationsWithCount linkifies citations and returns how many unique
// article links were created (for the "Leyes N" badge in the reader toolbar).
func LinkifyLegalCitationsWithCount(htmlIn, leyesBaseURL string) (string, int) {
	base := strings.TrimRight(strings.TrimSpace(leyesBaseURL), "/")
	if base == "" || htmlIn == "" {
		return htmlIn, 0
	}
	var out strings.Builder
	seen := make(map[string]struct{})
	inCode := 0
	inAnchor := 0
	i := 0
	for i < len(htmlIn) {
		lt := strings.IndexByte(htmlIn[i:], '<')
		if lt < 0 {
			chunk := htmlIn[i:]
			if inCode == 0 && inAnchor == 0 {
				chunk = replaceCitations(chunk, base, seen)
			}
			out.WriteString(chunk)
			break
		}
		if lt > 0 {
			chunk := htmlIn[i : i+lt]
			if inCode == 0 && inAnchor == 0 {
				chunk = replaceCitations(chunk, base, seen)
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
	return out.String(), len(seen)
}

func replaceCitations(text, base string, seen map[string]struct{}) string {
	return reLawCitation.ReplaceAllStringFunc(text, func(match string) string {
		sub := reLawCitation.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		artNum := sub[1]
		lawKey := strings.ToLower(strings.TrimSpace(sub[2]))
		idBoe, ok := knownLaws[lawKey]
		if !ok {
			return match
		}
		seen[idBoe+"#"+artNum] = struct{}{}
		href := fmt.Sprintf("%s/l/%s#art=art-%s", base, idBoe, artNum)
		return fmt.Sprintf(`<a class="cite-link" href="%s" target="_blank" rel="noopener">%s</a>`, href, match)
	})
}
