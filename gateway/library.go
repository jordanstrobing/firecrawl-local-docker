package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxArchive  = 60 << 20  // bytes to download
	maxUnpacked = 600 << 20 // bytes to go through
	maxKept     = 24 << 20  // bytes to keep of each kind of file
	maxFile     = 1 << 20
	maxReleases = 8     // to list
	maxRanked   = 5_000 // passages
)

type libraryInput struct {
	Registry string `json:"registry" jsonschema:"npm, pypi, crates or go"`
	Name     string `json:"name" jsonschema:"as in the registry, such as @scope/name; for go, the module path"`
	Find     string `json:"find,omitempty" jsonschema:"what to look for, such as a function, or a question followed by other words for it"`
	Since    string `json:"since,omitempty" jsonschema:"a version you know or have installed, to get what changed after it"`
	Version  string `json:"version,omitempty" jsonschema:"instead of the newest"`
	File     string `json:"file,omitempty" jsonschema:"a file of the package to read"`
	Offset   int    `json:"offset,omitempty" jsonschema:"where to continue in the file"`
}

// library is what a registry says about a package.
type library struct {
	latest   string
	releases map[string]release // by version
	links    map[string]string  // by what they are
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

func (t *tools) readLibrary(ctx context.Context, _ *engine, in libraryInput) ([]mcp.Content, error) {
	registry, ok := registries[in.Registry]
	if !ok {
		return nil, fmt.Errorf("registry must be npm, pypi, crates or go, not %q", in.Registry)
	}
	in.Name = strings.TrimSpace(in.Name)
	lib, err := registry(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	version := lib.latest
	if in.Version != "" {
		if version, err = lib.closest(in.Version); err != nil {
			return nil, err
		}
	}
	about := lib.describe(in, version)
	pack, err := t.unpack(ctx, lib.releases[version].archive)
	if err != nil {
		return nil, fmt.Errorf("%s\n\nIts files can't be read: %w", about, err)
	}
	files := pack.files
	if pack.left > 0 {
		about += fmt.Sprintf("\n%d of its files aren't searched, because the package is so large", pack.left)
	}

	if in.File != "" {
		i := slices.IndexFunc(files, func(f file) bool { return f.path == in.File })
		if i < 0 {
			return nil, fmt.Errorf("%s has no readable file %s. Its files:\n%s", in.Name, in.File, listFiles(files))
		}
		part, next := clip(files[i].text, in.Offset, pageChars)
		if next > 0 {
			part += fmt.Sprintf("\n\n[%d of %d characters left. Continue with offset %d.]", len(files[i].text)-next, len(files[i].text), next)
		}
		return text(fmt.Sprintf("%s in %s %s\n\n%s", in.File, in.Name, version, part)), nil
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
		before, err := t.unpack(ctx, lib.releases[since].archive)
		if err != nil {
			return nil, err
		}
		all = changes(before.files, files)
		about += fmt.Sprintf("\n\nWhat changed in its files from %s to %s. Lines that start with - are gone and + are new.", since, version)
	}
	name := func(i int) string { return files[i].path }

	if in.Find != "" {
		found := format(withoutRepeats(rank(candidates(all, files, in.Find), in.Find, closeEnough)), len(files), name)
		return text(about + "\n\n" + cmp.Or(found, fmt.Sprintf("Nothing in it matches %q. Its files:\n%s", in.Find, listFiles(files)))), nil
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
	return text(about + "\n\nFiles:\n" + listFiles(files)), nil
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
	if version != l.latest {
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
	if in.Since != "" {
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

// closest is a release as the registry writes it. An incomplete version, such
// as 2 or 2.1, means the first release of it.
func (l *library) closest(version string) (string, error) {
	if _, ok := l.releases[version]; ok {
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

var number = regexp.MustCompile(`\d+`)

func compareVersions(a, b string) int {
	numbers := func(version string) []int {
		var parts []int
		for _, part := range number.FindAllString(version, -1) {
			n, _ := strconv.Atoi(part)
			parts = append(parts, n)
		}
		for len(parts) > 0 && parts[len(parts)-1] == 0 { // 2.0 is 2
			parts = parts[:len(parts)-1]
		}
		return parts
	}
	return slices.Compare(numbers(a), numbers(b))
}

// unstable reports whether a version is a preview, such as 2.0.0-beta.1 or 2.0rc1.
func unstable(version string) bool {
	version = strings.ReplaceAll(strings.TrimPrefix(version, "v"), ".post", "")
	version, _, _ = strings.Cut(version, "+")
	return strings.ContainsFunc(version, unicode.IsLetter)
}

var registries = map[string]func(ctx context.Context, name string) (*library, error){
	"npm": func(ctx context.Context, name string) (*library, error) {
		var answer struct {
			Tags     map[string]string `json:"dist-tags"`
			Time     map[string]time.Time
			Homepage string
			Versions map[string]struct {
				Dist       struct{ Tarball string }
				Deprecated any // a message, or sometimes false
			}
		}
		var source struct{ Repository struct{ URL string } } // sometimes a string
		if err := registryJSON(ctx, "https://registry.npmjs.org/"+strings.ReplaceAll(url.PathEscape(name), "%40", "@"), &answer, &source); err != nil {
			return nil, err
		}
		repository := strings.TrimSuffix(strings.TrimPrefix(source.Repository.URL, "git+"), ".git")
		if repository != "" && !strings.Contains(repository, ":") {
			repository = "https://github.com/" + repository // npm's short form
		}
		lib := &library{latest: answer.Tags["latest"], releases: map[string]release{}, links: map[string]string{
			"Homepage": answer.Homepage, "Source": repository,
		}}
		for version, v := range answer.Versions {
			warning, _ := v.Deprecated.(string)
			lib.releases[version] = release{answer.Time[version], v.Dist.Tarball, warning}
		}
		return lib, nil
	},
	"pypi": func(ctx context.Context, name string) (*library, error) {
		var answer struct {
			Info struct {
				Version string
				Links   map[string]string `json:"project_urls"`
			}
			Releases map[string][]struct {
				Kind   string    `json:"packagetype"`
				At     time.Time `json:"upload_time_iso_8601"`
				URL    string
				Yanked bool
			}
		}
		if err := registryJSON(ctx, "https://pypi.org/pypi/"+url.PathEscape(name)+"/json", &answer); err != nil {
			return nil, err
		}
		lib := &library{latest: answer.Info.Version, releases: map[string]release{}, links: answer.Info.Links}
		for version, files := range answer.Releases {
			for _, f := range files {
				// The source has the changelog and documentation; the others are for installing.
				if _, ok := lib.releases[version]; !f.Yanked && (!ok || f.Kind == "sdist") {
					lib.releases[version] = release{at: f.At, archive: f.URL}
				}
			}
		}
		return lib, nil
	},
	"crates": func(ctx context.Context, name string) (*library, error) {
		var answer struct {
			Crate struct {
				Name, Homepage, Documentation, Repository string
				Stable                                    string `json:"max_stable_version"`
				Newest                                    string `json:"newest_version"`
			}
			Versions []struct {
				Num    string
				At     time.Time `json:"created_at"`
				Yanked bool
			}
		}
		if err := registryJSON(ctx, "https://crates.io/api/v1/crates/"+url.PathEscape(name), &answer); err != nil {
			return nil, err
		}
		crate := answer.Crate
		lib := &library{latest: cmp.Or(crate.Stable, crate.Newest), releases: map[string]release{}, links: map[string]string{
			"Homepage": crate.Homepage, "Documentation": crate.Documentation, "Source": crate.Repository,
		}}
		for _, v := range answer.Versions {
			if !v.Yanked {
				lib.releases[v.Num] = release{at: v.At, archive: fmt.Sprintf("https://static.crates.io/crates/%s/%[1]s-%s.crate", crate.Name, v.Num)}
			}
		}
		return lib, nil
	},
	"go": func(ctx context.Context, name string) (*library, error) {
		// Module paths are written with !a for A: https://go.dev/ref/mod#goproxy-protocol
		var escaped strings.Builder
		for _, r := range name {
			if unicode.IsUpper(r) {
				escaped.WriteByte('!')
			}
			escaped.WriteRune(unicode.ToLower(r))
		}
		module := "https://proxy.golang.org/" + escaped.String()
		var newest struct {
			Version string
			Time    time.Time
		}
		if err := registryJSON(ctx, module+"/@latest", &newest); err != nil {
			return nil, err
		}
		list, err := download(ctx, module+"/@v/list")
		if err != nil {
			return nil, err
		}
		lib := &library{latest: newest.Version, releases: map[string]release{}, links: map[string]string{"Documentation": "https://pkg.go.dev/" + name}}
		for _, version := range append(strings.Fields(string(list)), newest.Version) {
			lib.releases[version] = release{archive: module + "/@v/" + version + ".zip"}
		}
		lib.releases[newest.Version] = release{at: newest.Time, archive: module + "/@v/" + newest.Version + ".zip"}
		return lib, nil
	},
}

// registryJSON decodes a registry's answer. The results after the first may
// not fit it.
func registryJSON(ctx context.Context, address string, result any, optional ...any) error {
	data, err := download(ctx, address)
	if err != nil {
		return err
	}
	for _, other := range optional {
		_ = json.Unmarshal(data, other)
	}
	return json.Unmarshal(data, result)
}

// registryHosts are the only places to download from, whatever a registry's
// answer or a redirect says.
var registryHosts = []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "crates.io", "static.crates.io", "proxy.golang.org"}

var registryClient = &http.Client{CheckRedirect: func(req *http.Request, before []*http.Request) error {
	if len(before) > 5 {
		return errors.New("the registry redirects too often")
	}
	if !slices.Contains(registryHosts, req.URL.Hostname()) {
		return fmt.Errorf("%s isn't a registry", req.URL.Hostname())
	}
	return nil
}}

func download(ctx context.Context, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(registryHosts, req.URL.Hostname()) {
		return nil, fmt.Errorf("%s isn't a registry", req.URL.Hostname())
	}
	req.Header.Set("User-Agent", "firecrawl-local-docker (+https://github.com/jordanstrobing/firecrawl-local-docker)") // crates.io asks for one
	resp, err := registryClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errTooSlow
		}
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, errors.New("the registry doesn't have it. Check the name")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if len(data) > maxArchive {
		return nil, fmt.Errorf("they're larger than %d MB. Try read_page or search_site on its documentation", maxArchive>>20)
	}
	return data, err
}

// unpack downloads a package and returns the files worth reading, documentation first.
func (t *tools) unpack(ctx context.Context, archive string) (*contents, error) {
	if archive == "" {
		return nil, errors.New("the registry has no files for that version")
	}
	if pack, ok := t.packages.get(archive); ok {
		return pack, nil
	}
	data, err := download(ctx, archive)
	if err != nil {
		return nil, err
	}
	var files []file
	left := 0
	kept := map[int]int64{}
	add := func(name string, size int64, open func() (io.Reader, error)) error {
		kind := kindOf(name)
		if kind == useless || size == 0 {
			return nil
		}
		if size > maxFile || kept[kind]+size > maxKept {
			if kind != compiled {
				left++
			}
			return nil
		}
		r, err := open()
		if err != nil {
			return err
		}
		content, err := io.ReadAll(io.LimitReader(r, maxFile))
		if err != nil {
			return err
		}
		if utf8.Valid(content) {
			kept[kind] += size
			files = append(files, file{name, strings.ReplaceAll(string(content), "\r\n", "\n"), kind})
		}
		return nil
	}
	if strings.HasSuffix(archive, ".zip") || strings.HasSuffix(archive, ".whl") {
		err = eachZip(data, add)
	} else {
		err = eachTar(data, add)
	}
	if err != nil {
		return nil, fmt.Errorf("the package can't be unpacked: %w", err)
	}
	pack := &contents{tidy(files), left}
	t.packages.put(archive, pack)
	return pack, nil
}

type addFile func(name string, size int64, open func() (io.Reader, error)) error

func eachZip(data []byte, add addFile) error {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	for _, f := range archive.File {
		if err := add(f.Name, int64(min(f.UncompressedSize64, maxFile+1)), func() (io.Reader, error) { return f.Open() }); err != nil {
			return err
		}
	}
	return nil
}

func eachTar(data []byte, add addFile) error {
	unzipped, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	archive := tar.NewReader(io.LimitReader(unzipped, maxUnpacked))
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg {
			if err := add(header.Name, header.Size, func() (io.Reader, error) { return archive, nil }); err != nil {
				return err
			}
		}
	}
}

var (
	prose  = regexp.MustCompile(`(?i)\.(md|mdx|rst|txt)$|(^|/)(readme|changelog|changes|history|news)$`)
	code   = regexp.MustCompile(`\.(d\.[cm]?ts|[cm]?[jt]sx?|svelte|vue|pyi?|rs|go|graphql|proto|sql)$`)
	aside  = regexp.MustCompile(`(?i)(^|/)(\.[^/]*|tests?|__tests__|testdata|fixtures|benchmarks?|benches|node_modules|vendor|_vendor|third_party|compiled|locales?|[^/]*\.egg-info|[^/]*\.dist-info)/|[._-]min\.|_test\.go$|\.(test|spec)\.|(^|/)(licen[cs]e|copying|authors|contributing|code_of_conduct|third.?party)[^/]*$`)
	news   = regexp.MustCompile(`(?i)(^|/)(change(s|log)|history|news|releases?|whatsnew|release.?notes)(\.[a-z]+$|/|$)`)
	script = regexp.MustCompile(`\.[cm]?jsx?$`)
	typed  = regexp.MustCompile(`\.d\.[cm]?ts$`)
)

// The kinds of files, the most useful to someone who uses the package first.
const (
	changelog = iota
	documentation
	source
	compiled
	useless
)

func kindOf(name string) int {
	switch {
	case aside.MatchString(name):
		return useless
	case prose.MatchString(name) && news.MatchString(name):
		return changelog
	case prose.MatchString(name):
		return documentation
	case script.MatchString(name):
		return compiled
	case code.MatchString(name):
		return source
	}
	return useless
}

// tidy sorts a package's files by kind and depth, and drops the folder they're all in and generated copies.
func tidy(files []file) []file {
	if len(files) == 0 {
		return files
	}
	top, _, _ := strings.Cut(files[0].path, "/")
	if before, _, found := strings.Cut(files[0].path, "@"); found && strings.Contains(before, "/") { // Go: host/module@version/
		version, _, _ := strings.Cut(files[0].path[len(before):], "/")
		top = before + version
	}
	if !slices.ContainsFunc(files, func(f file) bool { return !strings.HasPrefix(f.path, top+"/") }) {
		for i := range files {
			files[i].path = strings.TrimPrefix(files[i].path, top+"/")
		}
	}
	names := map[string]bool{}
	for _, f := range files {
		names[f.path] = true
	}
	hasTypes := slices.ContainsFunc(files, func(f file) bool { return typed.MatchString(f.path) })
	files = slices.DeleteFunc(files, func(f file) bool {
		if hasTypes && f.kind == compiled {
			return true // the declarations say it better
		}
		other := strings.NewReplacer(".d.cts", ".d.ts", ".d.mts", ".d.ts").Replace(f.path)
		return other != f.path && names[other]
	})
	slices.SortStableFunc(files, func(a, b file) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(strings.Count(a.path, "/"), strings.Count(b.path, "/")), cmp.Compare(a.path, b.path))
	})
	return files
}

func listFiles(files []file) string {
	var names []line
	for _, f := range files {
		names = append(names, line{len(f.text), f.path})
	}
	return "(size: name)\n" + list(names, 60)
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
