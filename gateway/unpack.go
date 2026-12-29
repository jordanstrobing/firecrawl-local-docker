package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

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
		if size > maxFile || kept[kind]+size > maxKept[kind] {
			if kind != compiled {
				left++
			}
			return nil
		}
		var content bytes.Buffer
		r, err := open()
		if err == nil {
			content.Grow(int(size) + bytes.MinRead)
			_, err = content.ReadFrom(io.LimitReader(r, maxFile))
		}
		if errors.Is(err, errTooLarge) { // the parts downloaded so far are useful
			left++
			return nil
		}
		if err != nil {
			return err
		}
		if utf8.Valid(content.Bytes()) {
			kept[kind] += size
			written := strings.ReplaceAll(content.String(), "\r\n", "\n")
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
	if errors.Is(err, errTooLarge) && len(files) > 0 { // what comes first is useful
		left++
		err = nil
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
	limited := &io.LimitedReader{R: unzipped, N: maxUnpacked}
	archive := tar.NewReader(limited)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if limited.N <= 0 {
			return errTooLarge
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

// maxKept is how many bytes to keep of each kind of file.
var maxKept = map[int]int64{changelog: 4 << 20, documentation: 12 << 20, source: 48 << 20, compiled: 16 << 20}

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

// inGem returns the archive with a gem's files, which is inside another.
func inGem(gem []byte) []byte {
	outer := tar.NewReader(bytes.NewReader(gem))
	for {
		header, err := outer.Next()
		if err != nil {
			return nil
		}
		if header.Name == "data.tar.gz" {
			inner, _ := io.ReadAll(io.LimitReader(outer, maxArchive))
			return inner
		}
	}
}
