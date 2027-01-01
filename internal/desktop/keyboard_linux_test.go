package desktop

import (
	"testing"

	"github.com/jezek/xgb"
)

func TestKeyboardLevelsAndRelease(t *testing.T) {
	// XKB GetMap reply with one key, two groups, and four levels per group.
	data := make([]byte, 40)
	xgb.Put16(data[12:], 3)
	data[15] = 1
	data[17] = 24
	data[20] = 1
	data = append(data, 129, 129, 0, 0, 4, 3, 0, 0)

	masks := []byte{1, 128, 129}

	for i, mask := range masks {
		data = append(data, 1, mask, byte(i+1), mask, 0, 0, 0, 0)
	}

	data = append(data, 0, 0, 0, 0, 2, 4, 8, 0)

	keys := []uint32{'q', 'Q', '@', 0x7d9, 'a', 'A', '~', 0xfe51}

	for _, key := range keys {
		var b [4]byte

		xgb.Put32(b[:], key)
		data = append(data, b[:]...)
	}

	for i := range len(data) {
		_, err := parseKeymap(data[:i])
		if err == nil {
			t.Fatalf("accepted truncated map of length %d", i)
		}
	}

	m, err := parseKeymap(data)
	if err != nil {
		t.Fatal(err)
	}

	w := window{keys: m}

	states := map[uint16]uint32{0: 'q', 1: 'Q', 128: '@', 1 << 13: 'a', 1<<13 | 129: 0xfe51}

	for state, want := range states {
		down := w.key(24, state, true)
		repeat := w.key(24, 0, true)
		up := w.key(24, 0, false)

		if down.key != want || down != repeat || up.key != want || up.down {
			t.Fatal(state, down, repeat, up)
		}
	}
}
