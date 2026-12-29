package main

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	passageChars = 400   // about how much text is ranked as one piece
	foundChars   = 4_000 // about what one search returns
	maxDistinct  = 50    // passages checked for repeats
	maxLeads     = 10    // places it only names after that

	// Measured on questions about documentation sites: right answers are mostly
	// above 0.4 and text about something else is below it.
	closeEnough   = 0.4
	veryClose     = 0.55
	meaningWeight = 2 // against 1 for the words of the best match
)

// passage is a piece of a page: whole paragraphs, list items, table rows or
// code, from one section.
type passage struct {
	page    int // index into the pages searched
	offset  int
	section string // the headings above it
	text    string
	score   float64
	close   float64 // to the query in meaning: 1 is the same
}

// passages splits a page into pieces to rank. Together they are the whole page
// except its headings, which each piece carries in section.
func passages(page int, text string) []passage {
	var all []passage
	var path []string // the current heading of each level
	start, at := 0, 0
	fence := ""
	cut := func(end int) {
		if strings.TrimSpace(text[start:end]) != "" {
			var above []string
			for _, heading := range path {
				if heading != "" {
					above = append(above, heading)
				}
			}
			all = append(all, passage{page: page, offset: start, section: strings.Join(above, " > "), text: strings.TrimSpace(text[start:end])})
		}
		start = end
	}
	for raw := range strings.Lines(text) {
		trimmed := strings.TrimSpace(raw)
		level := len(raw) - len(strings.TrimLeft(raw, "#"))
		switch {
		case fence != "":
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			fence = trimmed[:3]
		case level > 0 && level <= 6:
			cut(at)
			path = append(path[:min(level-1, len(path))], make([]string, max(0, level-1-len(path)))...)
			path = append(path, shorten(strings.TrimSpace(raw[level:]), 100))
			start = at + len(raw)
		}
		at += len(raw)
		// End a piece between paragraphs, or between lines if it gets long.
		if size := at - start; size > 2*passageChars || (size > passageChars && fence == "" && trimmed == "") {
			cut(at)
		}
	}
	cut(at)
	return all
}

var (
	link   = regexp.MustCompile(`!?\[([^\[\]]*)\]\([^()\s]*(?:\([^()\s]*\)[^()\s]*)*\)`)
	inWord = regexp.MustCompile(`([\p{Ll}\d])(\p{Lu})`)
)

// words splits text into words to compare: lower case, without common endings,
// and with identifiers such as maxRetries also in parts. Scripts written
// without spaces are split into pairs of characters.
func words(text string) []string {
	var found []string
	for _, field := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		parts := strings.Fields(inWord.ReplaceAllString(field, "$1 $2"))
		if len(parts) > 1 {
			parts = append(parts, field)
		}
		for _, part := range parts {
			runes := []rune(strings.ToLower(part))
			if len(runes) > 1 && unicode.In(runes[0], unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai) {
				for i := range runes[1:] {
					found = append(found, string(runes[i:i+2]))
				}
				continue
			}
			found = append(found, stem(string(runes)))
		}
	}
	return found
}

func stem(word string) string {
	if short, ok := strings.CutSuffix(word, "ies"); ok && len(short) >= 2 {
		return short + "y"
	}
	for _, ending := range []string{"ing", "ed", "es", "s", "e"} {
		if short, ok := strings.CutSuffix(word, ending); ok && len(short) >= 3 {
			return short
		}
	}
	return word
}

// Words that say nothing about what a question is about.
var stopWords = func() map[string]bool {
	set := map[string]bool{}
	for _, word := range words("a an and are as at be by can do does for from has have how i if in is it its my of on or should that the their there this to was what when where which who why will with would you your") {
		set[word] = true
	}
	return set
}()

// rank returns the passages that fit query, best first. It scores them by the
// words they share with it (BM25, which favors words that are rare in these
// pages) and by how close they are in meaning. The ones that contain the query
// as it is come first. Ones that share no words fit if they're closer than
// closest.
func rank(all []passage, query string, closest float64) []passage {
	// Without the addresses of links, which can be most of the text. Reading the
	// page shows them.
	raw := all
	all = slices.Clone(all)
	for i := range all {
		all[i].text = link.ReplaceAllString(all[i].text, "$1")
	}

	exact := strings.ToLower(strings.TrimSpace(query))
	wanted := words(query)
	if meaningful := slices.DeleteFunc(slices.Clone(wanted), func(w string) bool { return stopWords[w] }); len(meaningful) > 0 {
		wanted = meaningful
	}
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)

	counts := make([]map[string]float64, len(all))
	lengths := make([]float64, len(all))
	containing := map[string]float64{}
	total := 0.0
	for i, p := range all {
		counts[i] = map[string]float64{}
		body := words(p.text)
		for _, word := range body {
			counts[i][word]++
		}
		for _, word := range words(p.section) {
			counts[i][word] += 2 // a heading says what the text under it is about
		}
		for word := range counts[i] {
			containing[word]++
		}
		lengths[i] = float64(len(body))
		total += lengths[i]
	}
	average := max(total/float64(max(len(all), 1)), 1)

	const k, b = 1.2, 0.5
	most := 0.0
	for i := range all {
		p := &all[i]
		for _, word := range wanted {
			if n := counts[i][word]; n > 0 {
				rarity := math.Log(1 + (float64(len(all))-containing[word]+0.5)/(containing[word]+0.5))
				p.score += rarity * n * (k + 1) / (n + k*(1-b+b*lengths[i]/average))
			}
		}
		most = max(most, p.score)
	}

	var about []float32
	if meaning != nil && !strings.ContainsFunc(query, func(r rune) bool { return unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) }) {
		about = meaning.vector(query) // the model hardly knows other scripts
	}
	var found []passage
	for i, p := range all {
		if most > 0 {
			p.score /= most
		}
		if about != nil {
			p.close = similarity(about, meaning.vector(p.section+"\n"+p.text))
			if p.score > 0 || p.close > closest {
				p.score += meaningWeight * p.close
			}
		}
		switch {
		case strings.Contains(strings.ToLower(p.section+"\n"+p.text), exact):
			p.score += 1000
		case strings.Contains(strings.ToLower(raw[i].text), exact): // in an address
			p.text = raw[i].text
			p.score += 1000
		}
		if p.score > 0 {
			found = append(found, p)
		}
	}
	slices.SortStableFunc(found, func(a, b passage) int { return cmp.Compare(b.score, a.score) })
	return found
}

// withoutRepeats drops passages that say almost the same as a better one, such
// as the documentation of the next version of an API. It only looks at the ones
// that could be shown.
func withoutRepeats(found []passage) []passage {
	var kept []passage
	var said []map[string]bool
	for i, p := range found {
		if len(kept) == maxDistinct {
			return append(kept, found[i:]...)
		}
		set := map[string]bool{}
		for _, word := range words(p.text) {
			set[word] = true
		}
		repeats := slices.ContainsFunc(said, func(other map[string]bool) bool {
			both := 0
			for word := range set {
				if other[word] {
					both++
				}
			}
			return both*10 >= 8*(len(set)+len(other)-both) // 80% of their words in common
		})
		if !repeats {
			kept, said = append(kept, p), append(said, set)
		}
	}
	return kept
}

// search finds the passages in pages that fit query, best first.
func search(pages []string, query string) []passage {
	var all []passage
	for i, page := range pages {
		all = append(all, passages(i, page)...)
	}
	return withoutRepeats(rank(all, query, closeEnough))
}

// answered reports whether one of the passages is so close to the query that
// more pages would hardly help.
func answered(found []passage) bool {
	return slices.ContainsFunc(found, func(p passage) bool { return p.close >= veryClose })
}

// format shows the best passages under the page they're from. name gives the
// line to put above a page. It returns nothing if there are none.
func format(found []passage, pages int, name func(page int) string) string {
	shown := len(found)
	for i, size := 0, 0; i < len(found); i++ {
		if size += len(found[i].text) + len(found[i].section) + 10; size > foundChars && i > 0 {
			shown = i
			break
		}
	}
	byPlace := func(a, b passage) int { return cmp.Or(cmp.Compare(a.page, b.page), cmp.Compare(a.offset, b.offset)) }

	var b strings.Builder
	best := slices.SortedFunc(slices.Values(found[:shown]), byPlace)
	for i, p := range best {
		if i == 0 || best[i-1].page != p.page {
			fmt.Fprintf(&b, "%s\n\n", name(p.page))
		}
		fmt.Fprintf(&b, "[%d] %s\n%s\n\n", p.offset, p.section, p.text)
	}
	rest := slices.SortedFunc(slices.Values(found[shown:min(shown+maxLeads, len(found))]), byPlace)
	for i, p := range rest {
		if i == 0 {
			fmt.Fprint(&b, "Weaker matches, by offset:\n")
		}
		if pages > 1 && (i == 0 || rest[i-1].page != p.page) {
			fmt.Fprintln(&b, name(p.page))
		}
		fmt.Fprintf(&b, "%d: %s\n", p.offset, shorten(cmp.Or(p.section, p.text), 100))
	}
	return strings.TrimSpace(b.String())
}
