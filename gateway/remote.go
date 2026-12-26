package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
)

const (
	wholeArchive = 16 << 20 // up to this size, one download is quicker than parts
	blockSize    = 512 << 10
)

// remoteFile reads a file on a server, only downloading the blocks it needs.
type remoteFile struct {
	ctx     context.Context
	address string
	size    int64
	partial bool
	spent   atomic.Int64 // bytes downloaded

	mu     sync.Mutex
	blocks map[int64]func() ([]byte, error)
}

func openRemote(ctx context.Context, address string) (*remoteFile, error) {
	resp, err := request(ctx, address, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	f := &remoteFile{ctx: ctx, address: address, size: resp.ContentLength, blocks: map[int64]func() ([]byte, error){}}
	if f.size > wholeArchive && resp.Header.Get("Accept-Ranges") == "bytes" {
		f.partial = true
		return f, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxArchive {
		return nil, errTooLarge
	}
	f.size = int64(len(data))
	for start := int64(0); start < f.size; start += blockSize {
		block := data[start:min(start+blockSize, f.size)]
		f.blocks[start/blockSize] = func() ([]byte, error) { return block, nil }
	}
	return f, nil
}

// block downloads a block, once.
func (f *remoteFile) block(n int64) ([]byte, error) {
	f.mu.Lock()
	get, ok := f.blocks[n]
	if !ok {
		get = sync.OnceValues(func() ([]byte, error) {
			from, to := n*blockSize, min((n+1)*blockSize, f.size)
			if f.spent.Add(to-from) > maxArchive {
				return nil, errTooLarge
			}
			resp, err := request(f.ctx, f.address, fmt.Sprintf("bytes=%d-%d", from, to-1))
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				return nil, fmt.Errorf("the registry sent all of a file instead of a part")
			}
			block := make([]byte, to-from)
			_, err = io.ReadFull(resp.Body, block)
			return block, err
		})
		f.blocks[n] = get
	}
	f.mu.Unlock()
	return get()
}

// fetch downloads the blocks between two places in the file.
func (f *remoteFile) fetch(from, to int64) {
	for n := from / blockSize; n*blockSize < to; n++ {
		if _, err := f.block(n); err != nil {
			return // it's reported when that part is read
		}
	}
}

func (f *remoteFile) ReadAt(p []byte, at int64) (int, error) {
	done := 0
	for done < len(p) {
		if at >= f.size {
			return done, io.EOF
		}
		block, err := f.block(at / blockSize)
		if err != nil {
			return done, err
		}
		n := copy(p[done:], block[at%blockSize:])
		done += n
		at += int64(n)
	}
	return done, nil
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
