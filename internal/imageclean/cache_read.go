package imageclean

import "github.com/diskfs/go-diskfs/backend"

// Small diskfs reads otherwise issue a syscall per inode and re-read ancestors.
// This bounded read-only cache exists only until the filesystem is reopened for writing.
type cacheReadStorage struct {
	backend.Storage
	pages [cacheScanPages]cacheReadPage
}

type cacheReadPage struct {
	block uint64
	data  [blockSize]byte
}

func (storage *cacheReadStorage) ReadAt(buffer []byte, offset int64) (int, error) {
	if offset < 0 || len(buffer) == 0 || len(buffer) > blockSize {
		return storage.Storage.ReadAt(buffer, offset)
	}

	within := offset % blockSize
	if int64(len(buffer)) > blockSize-within {
		return storage.Storage.ReadAt(buffer, offset)
	}

	// Add one so zero-initialized slots cannot match the filesystem's first block.
	block := uint64(offset/blockSize) + 1
	page := &storage.pages[block%uint64(len(storage.pages))]

	if page.block != block {
		page.block = 0

		_, err := storage.Storage.ReadAt(page.data[:], offset-within)
		if err != nil {
			return storage.Storage.ReadAt(buffer, offset)
		}

		page.block = block
	}

	copy(buffer, page.data[within:])

	return len(buffer), nil
}
