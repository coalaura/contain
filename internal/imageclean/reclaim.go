package imageclean

import (
	"context"
	"fmt"
	"os"
)

func (diskLayout *layout) reclaim(ctx context.Context, disk *os.File) error {
	for index := range diskLayout.groups {
		err := ctx.Err()
		if err != nil {
			return err
		}

		if diskLayout.groups[index].uninitialized {
			continue
		}

		bitmap := diskLayout.bitmaps[index*blockSize:][:blockSize]
		groupStart := uint64(index) * blocksPerGroup
		limit := min(uint64(blocksPerGroup), diskLayout.blocks-groupStart)
		block := uint64(0)

		for block < limit {
			if bitmap[block/8]&(1<<(block%8)) != 0 {
				block++

				continue
			}

			start := block

			for block < limit && bitmap[block/8]&(1<<(block%8)) == 0 {
				block++
			}

			err = ctx.Err()
			if err != nil {
				return err
			}

			err = punchHole(disk, int64(groupStart+start)*blockSize, int64(block-start)*blockSize)
			if err != nil {
				return fmt.Errorf("reclaim free blocks: %w", err)
			}
		}
	}

	return nil
}
