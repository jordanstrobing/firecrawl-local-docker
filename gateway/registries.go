package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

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
		folder := "https://" + mavenCentral + "/maven2/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/"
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
			lib.links["Source"] = strings.TrimSuffix(string(onGitHub.Find(about)), ".git")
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
