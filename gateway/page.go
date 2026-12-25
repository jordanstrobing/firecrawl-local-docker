package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	pageChars   = 20_000 // what one read returns: about 5,000 tokens
	maxHeadings = 40
	maxMatches  = 20
	maxURLs     = 200
)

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

// matches finds the lines that contain query, ignoring case, with the text
// around it. Offsets point at the start of the line, or near the match in a
// long one, so that reading from there shows it.
func matches(text, query string) []line {
	query = strings.ToLower(query)
	var found []line
	at := 0
	for raw := range strings.Lines(text) {
		start := at
		at += len(raw)
		lower := strings.ToLower(raw)
		i := strings.Index(lower, query)
		if i < 0 {
			continue
		}
		if len(lower) != len(raw) { // lowercasing changed lengths, so i is approximate
			i = min(i, len(raw))
		}
		from := 0
		if i > 150 {
			from = runeStart(raw, i-150)
		}
		found = append(found, line{start + from, shorten(strings.TrimSpace(raw[from:]), 300)})
	}
	return found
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
