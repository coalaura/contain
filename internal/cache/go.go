package cache

import "path"

func collectGo(root Root) ([]candidate, error) {
	shards, err := root.ReadDir(".", nil)
	if err != nil {
		return nil, err
	}

	entries := make([]candidate, 0, 1024)

	for _, shard := range shards {
		if !shard.IsDir() || !hexName(shard.Name(), 2) {
			continue
		}

		children, childErr := root.ReadDir(shard.Name(), shard)
		if childErr != nil {
			return nil, childErr
		}

		for _, child := range children {
			name := child.Name()
			if len(name) != 66 || !hexName(name[:64], 64) || name[:2] != shard.Name() || (name[64:] != "-a" && name[64:] != "-d") {
				continue
			}

			entries, err = appendCandidate(entries, root, path.Join(shard.Name(), name), child, true)
			if err != nil {
				return nil, err
			}
		}
	}

	return entries, nil
}

func hexName(name string, length int) bool {
	if len(name) != length {
		return false
	}

	for _, character := range name {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}

	return true
}
