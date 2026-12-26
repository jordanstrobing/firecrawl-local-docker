package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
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
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxArchive  = 60 << 20  // bytes to download
	maxUnpacked = 600 << 20 // bytes to go through
	maxKept     = 48 << 20  // bytes to keep of each kind of file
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
			if next > 0 {
				part += fmt.Sprintf("\n\n[%d of %d characters left. Continue with offset %d.]", len(files[i].text)-next, len(files[i].text), next)
			}
			return text(fmt.Sprintf("%s in %s %s\n\n%s", in.File, in.Name, version, part)), nil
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
	first := ""
	for v := range l.releases {
		if !unstable(v) && compareVersions(v, version) >= 0 && (first == "" || compareVersions(v, first) < 0) {
			first = v
		}
	}
	if l.any != nil {
		l.releases[version] = l.any(version)
		return version, nil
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

// How Java libraries end the versions that are done.
var finished = regexp.MustCompile(`(?i)[.-](jre|android|final|release|ga|sp\d+)$`)

// unstable reports whether a version is a preview, such as 2.0.0-beta.1 or 2.0rc1.
func unstable(version string) bool {
	version = strings.ReplaceAll(strings.TrimPrefix(version, "v"), ".post", "")
	version, _, _ = strings.Cut(version, "+")
	version = finished.ReplaceAllString(version, "")
	return strings.ContainsFunc(version, unicode.IsLetter)
}

var registries = map[string]func(ctx context.Context, name string) (*library, error){
	"github": repoLibrary,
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
		if err := fetchJSON(ctx, "https://registry.npmjs.org/"+strings.ReplaceAll(url.PathEscape(name), "%40", "@"), &answer, &source); err != nil {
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
				Size   int
				Yanked bool
			}
		}
		if err := fetchJSON(ctx, "https://pypi.org/pypi/"+url.PathEscape(name)+"/json", &answer); err != nil {
			return nil, err
		}
		lib := &library{latest: answer.Info.Version, releases: map[string]release{}, links: answer.Info.Links}
		for version, files := range answer.Releases {
			smallest := 0
			for _, f := range files {
				// The source has the changelog and documentation; the others are for installing.
				original := f.Kind == "sdist" && f.Size <= maxArchive
				if !f.Yanked && (smallest == 0 || original || f.Size < smallest) {
					lib.releases[version] = release{at: f.At, archive: f.URL}
					smallest = f.Size
				}
				if original && !f.Yanked {
					break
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
		if err := fetchJSON(ctx, "https://crates.io/api/v1/crates/"+url.PathEscape(name), &answer); err != nil {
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
		if err := fetchJSON(ctx, module+"/@latest", &newest); err != nil {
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
		if strings.HasPrefix(name, "github.com/") {
			lib.links["Source"] = "https://" + strings.Join(strings.SplitN(name, "/", 4)[:min(3, strings.Count(name, "/")+1)], "/")
		}
		return lib, nil
	},
	"maven": func(ctx context.Context, name string) (*library, error) {
		group, artifact, ok := strings.Cut(name, ":")
		if !ok {
			return nil, fmt.Errorf("on maven, name must be like group:artifact, not %q", name)
		}
		folder := "https://repo1.maven.org/maven2/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/"
		data, err := download(ctx, folder+"maven-metadata.xml")
		if err != nil {
			return nil, err
		}
		var answer struct {
			Release  string   `xml:"versioning>release"`
			Versions []string `xml:"versioning>versions>version"`
		}
		if err := xml.Unmarshal(data, &answer); err != nil {
			return nil, err
		}
		lib := &library{latest: answer.Release, releases: map[string]release{}, links: map[string]string{}}
		for _, version := range answer.Versions {
			lib.releases[version] = release{archive: folder + version + "/" + artifact + "-" + version + "-sources.jar"}
			// What it calls the newest is what was published last, which can be
			// a fix for an old version.
			if !unstable(version) && (unstable(lib.latest) || compareVersions(version, lib.latest) > 0) {
				lib.latest = version
			}
		}
		if about, err := download(ctx, folder+lib.latest+"/"+artifact+"-"+lib.latest+".pom"); err == nil {
			lib.links["Source"] = string(onGitHub.Find(about))
		}
		return lib, nil
	},
	"rubygems": func(ctx context.Context, name string) (*library, error) {
		var answer []struct {
			Number, Platform string
			At               time.Time `json:"created_at"`
			Prerelease       bool
			Links            map[string]string `json:"metadata"`
		}
		if err := fetchJSON(ctx, "https://rubygems.org/api/v1/versions/"+url.PathEscape(name)+".json", &answer); err != nil {
			return nil, err
		}
		lib := &library{releases: map[string]release{}}
		for _, v := range answer { // the newest is first
			if v.Platform != "ruby" {
				continue // compiled for one kind of machine
			}
			lib.releases[v.Number] = release{at: v.At, archive: "https://rubygems.org/gems/" + name + "-" + v.Number + ".gem"}
			if lib.latest == "" && !v.Prerelease {
				lib.latest = v.Number
				lib.links = map[string]string{"Changelog": v.Links["changelog_uri"], "Documentation": v.Links["documentation_uri"], "Source": v.Links["source_code_uri"]}
			}
		}
		return lib, nil
	},
}

// fetchJSON decodes an API's answer. The results after the first may
// not fit it.
func fetchJSON(ctx context.Context, address string, result any, optional ...any) error {
	data, err := download(ctx, address)
	if err != nil {
		return err
	}
	for _, other := range optional {
		_ = json.Unmarshal(data, other)
	}
	return json.Unmarshal(data, result)
}

// officialHosts are the only places the gateway itself connects to, whatever an
// answer or a redirect says. Pages go through Firecrawl Local.
var officialHosts = []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "crates.io", "static.crates.io", "proxy.golang.org", "storage.googleapis.com",
	"api.github.com", "codeload.github.com", "raw.githubusercontent.com", "api.stackexchange.com", "publish.x.com", "repo1.maven.org", "rubygems.org"}

var officialClient = &http.Client{CheckRedirect: func(req *http.Request, before []*http.Request) error {
	if len(before) > 5 {
		return errors.New("the registry redirects too often")
	}
	if !slices.Contains(officialHosts, req.URL.Hostname()) {
		return fmt.Errorf("%s isn't one of the hosts to read from", req.URL.Hostname())
	}
	return nil
}}

func download(ctx context.Context, address string) ([]byte, error) {
	resp, err := request(ctx, address, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if len(data) > maxArchive {
		return nil, errTooLarge
	}
	return data, err
}

var errTooLarge = fmt.Errorf("they're larger than %d MB. Try read_page or search_site on its documentation", maxArchive>>20)

// request asks for a file, or only some of its bytes.
func request(ctx context.Context, address, part string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(officialHosts, req.URL.Hostname()) {
		return nil, fmt.Errorf("%s isn't one of the hosts to read from", req.URL.Hostname())
	}
	req.Header.Set("User-Agent", "firecrawl-local-docker (+https://github.com/jordanstrobing/firecrawl-local-docker)") // crates.io asks for one
	if req.URL.Hostname() == "api.github.com" && githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+githubToken)
	}
	if part != "" {
		req.Header.Set("Range", part)
	}
	resp, err := officialClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errTooSlow
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		return resp, nil
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, errMissing
	case resp.Header.Get("X-RateLimit-Remaining") == "0":
		return nil, limited(resp)
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%s limits how much it answers, and that's used up for now", req.URL.Host)
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return nil, errRefused
	}
	return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, resp.StatusCode)
}

// unpack downloads a package and returns the files worth reading, documentation first.
// With only, a file or folder, it leaves out everything else.
func (t *tools) unpack(ctx context.Context, archive, only string) (*contents, error) {
	if archive == "" {
		return nil, errors.New("the registry has no files for that version")
	}
	if pack, ok := t.packages.get(archive + "#" + only); ok {
		return pack, nil
	}
	var files []file
	left := 0
	kept := map[int]int64{}
	add := func(name string, size int64, open func() (io.Reader, error)) error {
		kind := kindIn(archive, name)
		if kind == useless || size == 0 || only != "" && !strings.Contains("/"+name+"/", "/"+only+"/") {
			return nil
		}
		if size > maxFile || kept[kind]+size > maxKept {
			if kind != compiled {
				left++
			}
			return nil
		}
		var content []byte
		r, err := open()
		if err == nil {
			content, err = io.ReadAll(io.LimitReader(r, maxFile))
		}
		if errors.Is(err, errTooLarge) { // the parts downloaded so far are useful
			left++
			return nil
		}
		if err != nil {
			return err
		}
		if utf8.Valid(content) {
			kept[kind] += size
			written := strings.ReplaceAll(string(content), "\r\n", "\n")
			if notice := heads.FindString(written); licensed.MatchString(notice) {
				written = written[len(notice):]
			}
			files = append(files, file{name, written, kind})
		}
		return nil
	}
	var err error
	if zipped.MatchString(archive) {
		err = eachZip(ctx, archive, add)
	} else {
		var data []byte
		if data, err = download(ctx, archive); err != nil {
			return nil, err
		}
		if strings.HasSuffix(archive, ".gem") {
			data = inGem(data)
		}
		err = eachTar(data, add)
	}
	if errors.Is(err, errMissing) {
		return nil, errors.New("the registry has no source code for that version")
	}
	if err != nil {
		return nil, fmt.Errorf("the package can't be unpacked: %w", err)
	}
	pack := &contents{tidy(files, installed.MatchString(archive)), left}
	t.packages.put(archive+"#"+only, pack)
	return pack, nil
}

type addFile func(name string, size int64, open func() (io.Reader, error)) error

// Archives whose folders are the ones to import from.
var installed = regexp.MustCompile(`\.(whl|jar)$`)

var zipped = regexp.MustCompile(`\.(zip|whl|jar)$`)

// eachZip reads an archive. Of a large one, it only downloads the parts that
// have files worth reading: a package can be 500 MB of compiled code and a few
// of text.
func eachZip(ctx context.Context, address string, add addFile) error {
	remote, err := openRemote(ctx, address)
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(remote, remote.size)
	if err != nil {
		return err
	}
	if remote.partial {
		var fetching sync.WaitGroup
		next := make(chan *zip.File)
		for range 12 {
			fetching.Go(func() {
				for f := range next {
					if start, err := f.DataOffset(); err == nil {
						remote.fetch(start, start+int64(f.CompressedSize64))
					}
				}
			})
		}
		for _, f := range archive.File {
			if kindIn(address, f.Name) < compiled && f.UncompressedSize64 <= maxFile {
				next <- f
			}
		}
		close(next)
		fetching.Wait()
	}
	for _, f := range archive.File {
		if remote.partial && kindIn(address, f.Name) == compiled {
			continue
		}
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
	code   = regexp.MustCompile(`\.(d\.[cm]?ts|[cm]?[jt]sx?|svelte|vue|pyi?|rs|go|graphql|proto|sql|java|kt|scala|rb|php|cs|swift|[ch]|cc|cpp|hpp|sh|ya?ml|toml)$|(^|/)(Dockerfile|Makefile)$`)
	aside  = regexp.MustCompile(`(?i)(^|/)(\.[^/]*|tests?|__tests__|testdata|fixtures|benchmarks?|benches|node_modules|vendor|_vendor|third_party|compiled|locales?|[^/]*\.egg-info|[^/]*\.dist-info)/|(^|[-._/])lock\.|\.lock$|[._-]min\.|_test\.go$|\.(test|spec)\.|(^|/)(licen[cs]e|copying|authors|contributing|code_of_conduct|third.?party)[^/]*$`)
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

// Many files start with the same page of license.
var (
	heads    = regexp.MustCompile(`^\s*(?:/\*(?s:.*?)\*/|(?://[^\n]*\n)+|(?:#[^\n]*\n)+)\s*`)
	licensed = regexp.MustCompile(`(?i)copyright|licen[cs]e`)
)

var native = regexp.MustCompile(`\.([ch]|cc|cpp|hpp)$`)

// kindIn is kindOf for a file of a particular archive.
func kindIn(archive, name string) int {
	kind := kindOf(name)
	switch {
	case kind == compiled && strings.HasPrefix(archive, githubArchives):
		return source // what is in a repository was written by someone
	case kind == source && strings.HasSuffix(archive, ".whl") && native.MatchString(name):
		return useless // to build against: PyTorch has 10,000 of them
	}
	return kind
}

// tidy sorts a package's files by kind and depth, and drops the folder they're all in, unless
// that's part of what to import, and generated copies.
func tidy(files []file, installed bool) []file {
	if len(files) == 0 {
		return files
	}
	top, _, _ := strings.Cut(files[0].path, "/")
	if before, _, found := strings.Cut(files[0].path, "@"); found && strings.Contains(before, "/") { // Go: host/module@version/
		version, _, _ := strings.Cut(files[0].path[len(before):], "/")
		top = before + version
	}
	if !installed && !slices.ContainsFunc(files, func(f file) bool { return !strings.HasPrefix(f.path, top+"/") }) {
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
