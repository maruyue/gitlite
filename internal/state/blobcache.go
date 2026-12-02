package state

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"gitlite/internal/gitobj"
	"gitlite/internal/remote"
)

// BlobCache stores content-addressed remote blobs as local files. This is the
// on-demand half of the working copy: only blobs that were actually read (or
// just uploaded) exist here.
type BlobCache struct {
	dir    string
	client *remote.Client

	mu       sync.Mutex
	inflight map[string]*fetchCall
	lru      *list.List
	items    map[string]*list.Element
	bytes    int64
	maxBytes int64
}

type fetchCall struct {
	done sync.WaitGroup
	data []byte
	err  error
}

type memItem struct {
	sha  string
	data []byte
}

func NewBlobCache(dir string, client *remote.Client) *BlobCache {
	return &BlobCache{
		dir:      dir,
		client:   client,
		inflight: map[string]*fetchCall{},
		lru:      list.New(),
		items:    map[string]*list.Element{},
		maxBytes: 64 << 20,
	}
}

func (c *BlobCache) path(sha string) string {
	return filepath.Join(c.dir, sha[:2], sha[2:])
}

func (c *BlobCache) Get(ctx context.Context, sha string) ([]byte, error) {
	if len(sha) != 40 {
		return nil, fmt.Errorf("invalid blob id %q", sha)
	}
	if data := c.memGet(sha); data != nil {
		return data, nil
	}
	c.mu.Lock()
	if call, ok := c.inflight[sha]; ok {
		c.mu.Unlock()
		call.done.Wait()
		return call.data, call.err
	}
	call := &fetchCall{}
	call.done.Add(1)
	c.inflight[sha] = call
	c.mu.Unlock()

	func() {
		defer func() {
			c.mu.Lock()
			delete(c.inflight, sha)
			c.mu.Unlock()
			call.done.Done()
		}()
		if data, err := c.readDisk(sha); err == nil {
			call.data = data
			return
		}
		if c.client == nil {
			call.err = errors.New("no remote client for blob fetch")
			return
		}
		data, err := c.client.GetBlob(ctx, sha)
		if err != nil {
			call.err = err
			return
		}
		if err := c.writeDisk(sha, data); err != nil {
			call.err = err
			return
		}
		call.data = data
	}()
	if call.err == nil {
		c.memPut(sha, call.data)
	}
	return call.data, call.err
}

func (c *BlobCache) Put(sha string, data []byte) error {
	if gitobj.BlobHash(data) != sha {
		return fmt.Errorf("cache put: blob checksum mismatch for %s", sha)
	}
	if err := c.writeDisk(sha, data); err != nil {
		return err
	}
	c.memPut(sha, data)
	return nil
}

func (c *BlobCache) readDisk(sha string) ([]byte, error) {
	data, err := os.ReadFile(c.path(sha))
	if err != nil {
		return nil, err
	}
	if gitobj.BlobHash(data) != sha {
		_ = os.Remove(c.path(sha))
		return nil, fmt.Errorf("corrupt cached blob %s", sha)
	}
	return data, nil
}

func (c *BlobCache) writeDisk(sha string, data []byte) error {
	p := c.path(sha)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (c *BlobCache) memGet(sha string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[sha]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*memItem).data
	}
	return nil
}

func (c *BlobCache) memPut(sha string, data []byte) {
	if int64(len(data)) > c.maxBytes/4 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[sha]; ok {
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&memItem{sha: sha, data: data})
	c.items[sha] = el
	c.bytes += int64(len(data))
	for c.bytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		it := back.Value.(*memItem)
		c.lru.Remove(back)
		delete(c.items, it.sha)
		c.bytes -= int64(len(it.data))
	}
}

// DiskSize reports the number of bytes currently held in the on-disk cache.
func (c *BlobCache) DiskSize() (int64, int) {
	var total int64
	var n int
	_ = filepath.Walk(c.dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
			n++
		}
		return nil
	})
	return total, n
}
