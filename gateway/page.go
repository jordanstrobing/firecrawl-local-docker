package main

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	pageChars   = 20_000 // what one read returns: about 5,000 tokens
	maxHeadings = 40
	maxURLs     = 200
)

// The first group of each is code, to leave alone.
var (
	picture = regexp.MustCompile(snippet + `|!\[(` + label + `)\]\(` + target + `\)`)
	anyLink = regexp.MustCompile(snippet + `|(!?)\[(` + label + `)\]\((` + target + `)\)`)
	tag     = regexp.MustCompile(snippet + `|<!?/?[a-zA-Z-][^<>]*>`)
	gap     = regexp.MustCompile(snippet + `|\n(?:[ \t]*\n){2,}`)
)

const (
	snippet = "(?s)(```.*?(?:```|\\z)|~~~.*?(?:~~~|\\z)|`[^`\n]+`)"
	label   = `(?:[^\[\]\\]|\\.|\[(?:[^\[\]\\]|\\.)*\])*`
	target  = `[^()\s]*(?:\([^()\s]*\)[^()\s]*)*(?:\s+"[^"\n]*")?`
)

// lighten leaves out addresses that say nothing to a reader, which can be most
// of a page's text: those of pictures, of places on the same page and of links
// without text. Links within the site lose its name.
func lighten(markdown, address string) string {
	page, err := url.Parse(address)
	if err != nil || page.Host == "" {
		return markdown
	}
	page.Fragment = ""
	site := page.Scheme + "://" + page.Host
	markdown = outsideCode(markdown, picture, func(groups []string) string {
		if strings.TrimSpace(groups[2]) == "" {
			return ""
		}
		return "![" + groups[2] + "]"
	})
	markdown = outsideCode(markdown, anyLink, func(groups []string) string {
		text, to := groups[3], groups[4]
		says := strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
		if before, _, found := strings.Cut(to, "#"); found && (before == "" || before == page.String()) {
			if !says { // the mark next to a heading, to copy its address
				return ""
			}
			return groups[2] + text
		}
		if strings.TrimSpace(text) == "" {
			return ""
		}
		if strings.TrimSuffix(to, "/") == strings.TrimSuffix(text, "/") {
			return groups[2] + to
		}
		if short, ok := strings.CutPrefix(to, site); ok && strings.HasPrefix(short, "/") {
			to = short
		}
		return groups[2] + "[" + text + "](" + to + ")"
	})
	return outsideCode(markdown, gap, func([]string) string { return "\n\n" })
}

// outsideCode replaces what pattern matches, except where its first group is code.
func outsideCode(markdown string, pattern *regexp.Regexp, with func(groups []string) string) string {
	return pattern.ReplaceAllStringFunc(markdown, func(match string) string {
		groups := pattern.FindStringSubmatch(match)
		if groups[1] != "" {
			return match
		}
		return with(groups)
	})
}

// clip returns the part of text that starts at offset and is at most size bytes
// long, ending at a line break if there's one near the end. next is the offset
// to continue from, or 0 at the end of the text.
func clip(text string, offset, size int) (part string, next int) {
	offset = runeStart(text, min(max(offset, 0), len(text)))
	if len(text)-offset <= size {
		return text[offset:], 0
	}
	end := runeStart(text, offset+size)
	if newline := strings.LastIndexByte(text[offset:end], '\n'); newline > size*3/4 {
		end = offset + newline + 1
	}
	return text[offset:end], end
}

// more says how to read the rest of a text that was cut at next.
func more(text string, next int) string {
	if next == 0 {
		return ""
	}
	return fmt.Sprintf("\n\n[%d of %d characters left. Continue with offset %d.]", len(text)-next, len(text), next)
}

// runeStart moves i back to the start of the character it falls in.
func runeStart(text string, i int) int {
	for i > 0 && i < len(text) && !utf8.RuneStart(text[i]) {
		i--
	}
	return i
}

type line struct {
	offset int
	text   string
}

// headings lists the markdown headings from offset on, skipping code blocks.
func headings(text string, offset int) []line {
	var found []line
	fence := ""
	at := 0
	for raw := range strings.Lines(text) {
		start := at
		at += len(raw)
		trimmed := strings.TrimSpace(raw)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:3]
			continue
		}
		if start >= offset && strings.HasPrefix(raw, "#") {
			found = append(found, line{start, shorten(trimmed, 100)})
		}
	}
	return found
}

// outline lists up to maxHeadings headings, leaving out the deepest levels first.
func outline(found []line) string {
	kept := found
	for level := 5; len(kept) > maxHeadings && level > 0; level-- {
		shallower := slices.DeleteFunc(slices.Clone(kept), func(l line) bool {
			return strings.HasPrefix(l.text, strings.Repeat("#", level+1))
		})
		if len(shallower) == 0 {
			break
		}
		kept = shallower
	}
	result := list(kept, maxHeadings)
	if left := len(found) - len(kept); left > 0 {
		result += fmt.Sprintf("(and %d subheadings)\n", left)
	}
	return result
}

func shorten(text string, size int) string {
	if len(text) <= size {
		return text
	}
	return text[:runeStart(text, size)] + "…"
}

// list formats lines as "offset: text", up to limit of them.
func list(lines []line, limit int) string {
	var b strings.Builder
	for i, l := range lines {
		if i == limit {
			fmt.Fprintf(&b, "(%d more)\n", len(lines)-limit)
			break
		}
		fmt.Fprintf(&b, "%d: %s\n", l.offset, l.text)
	}
	return b.String()
}

// listURLs lists the URLs in the same section as start, and only counts the
// others: a documentation site can have every page in a dozen languages. If the
// section has none, it lists them all.
func listURLs(start string, urls []string) string {
	section := sectionOf(start, urls)
	inside := slices.DeleteFunc(slices.Clone(urls), func(u string) bool { return !strings.HasPrefix(u, section) })
	var b strings.Builder
	if len(inside) == 0 || len(inside) == len(urls) {
		inside = urls
		fmt.Fprintf(&b, "%d URLs\n", len(urls))
	} else {
		fmt.Fprintf(&b, "%d URLs under %s (and %d elsewhere)\n", len(inside), section, len(urls)-len(inside))
	}
	for i, u := range inside {
		if i == maxURLs {
			fmt.Fprintf(&b, "(%d more: use search to narrow the list)\n", len(inside)-i)
			break
		}
		fmt.Fprintln(&b, u)
	}
	return b.String()
}

// sectionOf is start itself if there are pages below it, or the folder it's in.
func sectionOf(start string, urls []string) string {
	u, err := url.Parse(start)
	if err != nil {
		return start
	}
	u.RawQuery, u.Fragment = "", ""
	below := strings.TrimSuffix(u.String(), "/") + "/"
	if slices.ContainsFunc(urls, func(u string) bool { return strings.HasPrefix(u, below) }) {
		return below
	}
	if u.Path = u.Path[:strings.LastIndexByte(u.Path, '/')+1]; u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

// emptySections are the headings with nothing below them, which usually means
// that a browser only loads what's there once it's scrolled to.
func emptySections(text string) []string {
	found := headings(text, 0)
	level := func(heading string) int { return len(heading) - len(strings.TrimLeft(heading, "#")) }
	var empty []string
	for i, h := range found {
		end := len(text)
		if i+1 < len(found) {
			end = found[i+1].offset
			if level(found[i+1].text) > level(h.text) {
				continue
			}
		}
		title, below, _ := strings.Cut(text[h.offset:end], "\n")
		title = strings.TrimSpace(linked.ReplaceAllString(strings.TrimLeft(title, "#"), "$1"))
		if strings.TrimSpace(below) == "" && title != "" && len(title) < 80 {
			empty = append(empty, title)
		}
	}
	return empty
}

var linked = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
