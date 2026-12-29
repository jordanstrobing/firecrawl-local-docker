package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxArchive  = 60 << 20  // bytes to download
	maxUnpacked = 600 << 20 // bytes to go through
	maxFile     = 4 << 20
	maxReleases = 8     // to list
	maxRanked   = 5_000 // passages
)

type libraryInput struct {
	Registry string `json:"registry" jsonschema:"npm, pypi, crates, go, maven, rubygems or github"`
	Name     string `json:"name" jsonschema:"as in the registry, such as @scope/name; the module path for go; group:artifact for maven; owner/repo for github"`
	Find     string `json:"find,omitempty" jsonschema:"a function, or a question followed by other words for it"`
	Since    string `json:"since,omitempty" jsonschema:"a version (or for github, any tag, branch or commit) to get what changed after it"`
	Version  string `json:"version,omitempty" jsonschema:"instead of the newest"`
	File     string `json:"file,omitempty" jsonschema:"a file or folder to look in"`
	Offset   int    `json:"offset,omitempty" jsonschema:"where to continue in the file"`
}

// library is what a registry says about a package.
type library struct {
	latest   string
	releases map[string]release           // by version
	links    map[string]string            // by what they are
	notes    []note                       // about its releases, if already known
	any      func(version string) release // for ones that aren't listed
}

type release struct {
	at      time.Time
	archive string // its address
	warning string // from the ones who published it
}

// contents are the files of a package that are worth reading.
type contents struct {
	files []file
	left  int // how many were too much to keep
}

// file is one of them.
type file struct {
	path, text string
	kind       int
}

// librariesOpen lets two calls at a time unpack packages. A large one can take
// 200 MB, and the container has 2 GB.
var librariesOpen = make(chan struct{}, 2)

func (t *tools) readLibrary(ctx context.Context, _ *engine, in libraryInput) ([]mcp.Content, error) {
	registry, ok := registries[in.Registry]
	if !ok {
		return nil, fmt.Errorf("registry must be npm, pypi, crates, go, maven, rubygems or github, not %q", in.Registry)
	}
	in.Name = strings.TrimSpace(in.Name)
	lib, err := registry(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	select {
	case librariesOpen <- struct{}{}:
		defer func() { <-librariesOpen }()
	case <-ctx.Done():
		return nil, errTooSlow
	}
	version := lib.latest
	if in.Version != "" {
		if version, err = lib.closest(in.Version); err != nil {
			return nil, err
		}
	}
	about := lib.describe(in, version)
	in.File = strings.Trim(strings.TrimPrefix(in.File, "./"), "/")
	pack, err := t.unpack(ctx, lib.releases[version].archive, "")
	if err == nil && pack.left > 0 && in.File != "" {
		pack, err = t.unpack(ctx, lib.releases[version].archive, in.File)
	}
	if err != nil {
		return nil, fmt.Errorf("%s\n\nIts files can't be read: %w", about, err)
	}
	files := pack.files
	if pack.left > 0 {
		about += fmt.Sprintf("\n%d of its files are left out, because it's so large. Give file, a folder, to see only that", pack.left)
	}

	if i := slices.IndexFunc(files, func(f file) bool { return f.path == in.File }); in.File != "" && i >= 0 {
		if in.Find != "" {
			files = files[i : i+1]
		} else {
			part, next := clip(files[i].text, in.Offset, pageChars)
			return text(fmt.Sprintf("%s in %s %s\n\n%s", in.File, in.Name, version, part+more(files[i].text, next))), nil
		}
	} else if in.File != "" {
		folder := in.File + "/"
		inside := slices.DeleteFunc(slices.Clone(files), func(f file) bool { return !strings.HasPrefix(f.path, folder) })
		if len(inside) == 0 {
			return nil, fmt.Errorf("%s has no readable file %s. Closest:\n%s", in.Name, in.File, strings.Join(closestFiles(files, in.File), "\n"))
		}
		if files = inside; in.Find == "" && in.Since == "" {
			return text(fmt.Sprintf("%s in %s %s:\n%s", folder, in.Name, version, listFiles(files, folder))), nil
		}
	}

	var all []passage
	if in.Since == "" {
		all = split(files)
	} else {
		since, err := lib.closest(in.Since)
		if err != nil {
			return nil, err
		}
		if since == version {
			return text(about + "\n\nThat's the version to compare with, so nothing changed."), nil
		}
		before, err := t.unpack(ctx, lib.releases[since].archive, "")
		if err != nil {
			return nil, err
		}
		all = changes(before.files, files)
		if !slices.ContainsFunc(all, func(p passage) bool { return files[p.page].kind == changelog }) {
			if written := lib.writtenNotes(ctx, in.Name, since, version); written != "" {
				files = append(slices.Clone(files), file{"Release notes on GitHub", written, changelog})
				all = append(passages(len(files)-1, written), all...)
			} else if repo := lib.repository(); repo != "" {
				about += "\nIt has no changelog inside. Its makers may have written one: https://github.com/" + repo + "/releases"
			}
		}
		about += fmt.Sprintf("\n\nWhat changed in its files from %s to %s. Lines that start with - are gone and + are new.", since, version)
	}
	name := func(i int) string { return files[i].path }

	if in.Find != "" {
		found := format(withoutRepeats(rank(candidates(all, files, in.Find), in.Find, closeEnough)), len(files), name)
		return text(about + "\n\n" + cmp.Or(found, fmt.Sprintf("Nothing in it matches %q. Its files:\n%s", in.Find, listFiles(files, "")))), nil
	}
	if in.Since != "" {
		if len(all) == 0 {
			return text(about + "\n\nNo changes in the files that can be read."), nil
		}
		// Without a changelog, the code says more than edits to a README.
		slices.SortStableFunc(all, func(a, b passage) int {
			place := func(p passage) int {
				return slices.Index([]int{changelog, source, documentation}, files[p.page].kind)
			}
			return cmp.Compare(place(a), place(b))
		})
		count := map[int]int{}
		for _, p := range all {
			count[p.page]++
		}
		var changed []line
		for _, page := range slices.Sorted(maps.Keys(count)) {
			changed = append(changed, line{count[page], name(page)})
		}
		var b strings.Builder
		for i, p := range all {
			if b.Len() > 2*foundChars {
				break
			}
			if i == 0 || all[i-1].page != p.page {
				fmt.Fprintf(&b, "%s\n\n", name(p.page))
			}
			fmt.Fprintf(&b, "[%d] %s\n%s\n\n", p.offset, p.section, p.text)
		}
		return text(about + "\n\n" + b.String() + "Files that changed (places: name). Use find to see what matters to you:\n" + list(changed, 40)), nil
	}
	for _, f := range files {
		if strings.HasPrefix(strings.ToLower(f.path), "readme") {
			part, _ := clip(readable(f.text), 0, foundChars)
			about += fmt.Sprintf("\n\nStart of %s:\n\n%s", f.path, part)
			break
		}
	}
	if len(files) == 0 {
		return text(about + "\n\nIt has no files that can be read, so its code is somewhere else."), nil
	}
	return text(about + "\n\nFiles:\n" + listFiles(files, "")), nil
}

// readable drops what a README has to look good on GitHub.
func readable(readme string) string {
	nothing := func([]string) string { return "" }
	readme = outsideCode(readme, tag, nothing)
	readme = outsideCode(readme, picture, nothing)
	readme = outsideCode(readme, emptyLink, nothing)
	return strings.TrimSpace(outsideCode(readme, gap, func([]string) string { return "\n\n" }))
}

var emptyLink = regexp.MustCompile(snippet + `|\[\s*\](?:\([^()\s]*\)|\[[^\]]*\])`)

// describe is what to know about a package before looking inside.
func (l *library) describe(in libraryInput, version string) string {
	day := func(version string) string {
		if at := l.releases[version].at; !at.IsZero() {
			return " (" + at.Format(time.DateOnly) + ")"
		}
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s%s", in.Name, version, day(version))
	switch {
	case in.Registry == "github" && len(l.notes) > 0:
		fmt.Fprintf(&b, ". The newest release is %s%s", l.notes[0].Tag, day(l.notes[0].Tag))
	case in.Registry != "github" && version != l.latest:
		fmt.Fprintf(&b, ". The newest is %s%s", l.latest, day(l.latest))
	}
	if warning := l.releases[version].warning; warning != "" {
		fmt.Fprintf(&b, "\nDeprecated: %s", warning)
	}
	for _, kind := range slices.Sorted(maps.Keys(l.links)) {
		if l.links[kind] != "" {
			fmt.Fprintf(&b, "\n%s: %s", kind, l.links[kind])
		}
	}
	if _, listed := l.releases[in.Since]; in.Since != "" && (listed || in.Registry != "github") {
		between := slices.DeleteFunc(slices.Collect(maps.Keys(l.releases)), func(v string) bool {
			return unstable(v) || compareVersions(v, in.Since) <= 0 || compareVersions(v, version) > 0
		})
		slices.SortFunc(between, func(a, b string) int { return compareVersions(b, a) })
		fmt.Fprintf(&b, "\nReleases after %s: %d", in.Since, len(between))
		for i, v := range between {
			if i == maxReleases {
				b.WriteString(", …")
				break
			}
			fmt.Fprintf(&b, ", %s%s", v, day(v))
		}
	}
	return b.String()
}

// writtenNotes are the notes its makers wrote on GitHub for the releases after
// since. Many packages have no changelog inside.
func (l *library) writtenNotes(ctx context.Context, name, since, version string) string {
	notes := l.notes
	if repo := l.repository(); notes == nil && repo != "" {
		notes, _ = releaseNotes(ctx, repo)
	}
	if _, listed := l.releases[version]; version == "HEAD" || !listed || !number.MatchString(version) {
		version = "999999999"
	}
	var b strings.Builder
	for _, n := range notesBetween(notes, name, since, version) {
		fmt.Fprintf(&b, "# %s (%s)\n\n%s\n\n", n.Tag, n.At.Format(time.DateOnly), nested(strings.ReplaceAll(n.Body, "\r\n", "\n")))
	}
	return b.String()
}

// repository is where its source is on GitHub, if it says so.
func (l *library) repository() string {
	for _, kind := range slices.Sorted(maps.Keys(l.links)) {
		if m := githubPage.FindStringSubmatch(l.links[kind]); m != nil && !slices.Contains(notRepositories, strings.Split(m[1], "/")[0]) {
			return m[1]
		}
	}
	return ""
}

// closest is a release as the registry writes it. An incomplete version, such
// as 2 or 2.1, means the first release of it.
func (l *library) closest(version string) (string, error) {
	if _, ok := l.releases[version]; ok {
		return version, nil
	}
	if l.any != nil {
		l.releases[version] = l.any(version)
		return version, nil
	}
	first := ""
	for v := range l.releases {
		if !unstable(v) && compareVersions(v, version) >= 0 && (first == "" || compareVersions(v, first) < 0) {
			first = v
		}
	}
	if first == "" {
		return "", fmt.Errorf("there's no version %s. The newest is %s", version, l.latest)
	}
	return first, nil
}

// listFiles lists what is in a folder, as deep as fits.
func listFiles(files []file, folder string) string {
	const limit = 60
	names := []string{}
	sizes := map[string]int{}
	for depth := 1; ; depth++ {
		var level []string
		size, whole := map[string]int{}, true
		for _, f := range files {
			rest, ok := strings.CutPrefix(f.path, folder)
			if !ok {
				continue
			}
			name, amount := rest, len(f.text)
			if parts := strings.SplitAfterN(rest, "/", depth+1); len(parts) > depth {
				name, amount, whole = strings.Join(parts[:depth], ""), 1, false
			}
			if _, seen := size[name]; !seen {
				level = append(level, name)
			}
			size[name] += amount
		}
		if depth > 1 && len(level) > limit {
			break
		}
		names, sizes = level, size
		if whole {
			break
		}
	}
	if slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, "/") }) {
		slices.Sort(names)
	}
	var lines []line
	for _, name := range names {
		lines = append(lines, line{sizes[name], name})
	}
	return "(size: name, or for folders, how many files)\n" + list(lines, 2*limit)
}

// split cuts files into pieces to rank.
func split(files []file) []passage {
	var all []passage
	for i, f := range files {
		if f.kind <= documentation {
			all = append(all, passages(i, f.text)...)
			continue
		}
		lines := strings.SplitAfter(f.text, "\n")
		start, at, size := 0, 0, 0
		for n, l := range lines {
			at += len(l)
			size += len(l)
			if last := n == len(lines)-1; last || size > 3*passageChars || (size > passageChars && strings.TrimSpace(l) == "") {
				if body := strings.TrimRight(f.text[at-size:at], "\n "); strings.TrimSpace(body) != "" {
					all = append(all, passage{page: i, offset: at - size, section: inside(lines, start), text: body})
				}
				start, size = n+1, 0
			}
		}
	}
	return all
}

// candidates leaves out code that has none of the words in query, and then
// whatever has the fewest of them, to rank the rest in good time: a package can
// have 100,000 pieces.
func candidates(all []passage, files []file, query string) []passage {
	wanted := slices.DeleteFunc(words(query), func(w string) bool { return stopWords[w] })
	shared := map[int]int{} // by index in all
	for i, p := range all {
		if files[p.page].kind <= documentation {
			shared[i]++ // it can say it in other words
		}
		text := strings.ToLower(p.section + "\n" + p.text)
		for _, word := range wanted {
			if strings.Contains(text, word) {
				shared[i]++
			}
		}
	}
	best := slices.SortedFunc(maps.Keys(shared), func(a, b int) int {
		return cmp.Or(cmp.Compare(shared[b], shared[a]), cmp.Compare(a, b))
	})
	var kept []passage
	for _, i := range slices.Sorted(slices.Values(best[:min(maxRanked, len(best))])) {
		kept = append(kept, all[i])
	}
	return kept
}

// inside names what the line at i belongs to, such as the class of a method,
// judging by how far lines are indented.
func inside(lines []string, i int) string {
	var above []string
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) {
		return ""
	}
	indent := indentation(lines[i])
	for j := i - 1; j >= 0 && indent > 0; j-- {
		if trimmed := strings.TrimSpace(lines[j]); trimmed != "" && indentation(lines[j]) < indent && strings.ContainsFunc(trimmed, unicode.IsLetter) {
			indent = indentation(lines[j])
			above = append(above, shorten(trimmed, 100))
		}
	}
	slices.Reverse(above)
	return strings.Join(above, " > ")
}

func indentation(line string) int { return len(line) - len(strings.TrimLeft(line, " \t")) }

// changes are the differences between two versions of a package, in the order
// of after's files. Documentation only shows what's new.
func changes(before, after []file) []passage {
	old := map[string]string{}
	for _, f := range before {
		old[f.path] = f.text
	}
	// Files that moved to another folder, by name if there's one of it.
	moved := map[string]string{}
	still := map[string]bool{}
	for _, f := range after {
		still[f.path] = true
	}
	for _, f := range before {
		if name := path.Base(f.path); !still[f.path] {
			if _, more := moved[name]; more {
				moved[name] = ""
			} else {
				moved[name] = f.text
			}
		}
	}
	var all []passage
	for i, f := range after {
		was, ok := old[f.path]
		if !ok {
			was = moved[path.Base(f.path)]
		}
		if was == f.text {
			continue
		}
		if f.kind <= documentation {
			known := map[string]bool{"": true}
			for l := range strings.Lines(was) {
				known[strings.TrimSpace(l)] = true
			}
			for _, p := range passages(i, f.text) {
				lines := strings.Split(p.text, "\n")
				fresh := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return known[strings.TrimSpace(l)] })
				if len(fresh)*2 < len(lines) {
					p.text = strings.Join(fresh, "\n")
				}
				if strings.TrimSpace(p.text) != "" && len(fresh) > 0 {
					all = append(all, p)
				}
			}
			continue
		}
		all = append(all, hunks(i, was, f.text)...)
	}
	return all
}

// hunks are the lines that differ between two versions of a file. Lines that
// only moved don't count.
func hunks(page int, before, after string) []passage {
	was, is := strings.SplitAfter(before, "\n"), strings.SplitAfter(after, "\n")
	count := map[string]int{}
	for _, l := range was {
		count[l]++
	}
	added := make([]bool, len(is))
	for j, l := range is {
		if added[j] = count[l] == 0; !added[j] {
			count[l]--
		}
	}
	gone := make([]bool, len(was))
	for i := len(was) - 1; i >= 0; i-- {
		if gone[i] = count[was[i]] > 0; gone[i] {
			count[was[i]]--
		}
	}

	const context = 3 // lines that may come between two changes shown together
	var all []passage
	var b strings.Builder
	var same []string // unchanged lines since the last change
	at, offset, start := 0, 0, 0
	cut := func() {
		if strings.ContainsFunc(b.String(), unicode.IsLetter) {
			all = append(all, passage{page: page, offset: offset, section: inside(is, start), text: strings.TrimRight(b.String(), "\n")})
		}
		b.Reset()
	}
	write := func(sign, l string, j int) {
		if strings.TrimSpace(l) == "" {
			return
		}
		if len(same) > context || b.Len() > 3*passageChars {
			cut()
		}
		if b.Len() == 0 {
			offset, start = at, min(j, len(is)-1)
			same = same[max(0, len(same)-1):]
		}
		for _, l := range same {
			b.WriteString("  " + strings.TrimRight(l, "\n") + "\n")
		}
		same = nil
		b.WriteString(sign + strings.TrimRight(l, "\n") + "\n")
	}
	for i, j := 0, 0; i < len(was) || j < len(is); {
		switch {
		case i < len(was) && gone[i]:
			write("- ", was[i], j)
			i++
		case j < len(is) && added[j]:
			write("+ ", is[j], j)
			at += len(is[j])
			j++
		default:
			if j < len(is) {
				at += len(is[j])
				if strings.TrimSpace(is[j]) != "" {
					same = append(same, is[j])
				}
			}
			i, j = i+1, j+1
		}
	}
	cut()
	return all
}
