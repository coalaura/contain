package desktop

import (
	"errors"

	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"
)

// xgb has no generated XKB bindings. Use fixed requests from
// XKB 1.0 to read the server's actual group and modifier tables.
type keyType struct {
	mask   byte
	levels map[byte]byte
}

type keySymbols struct {
	types         [4]byte
	groups, width byte
	syms          []byte
}

type keymap struct {
	types   [256]keyType
	symbols [256]keySymbols
}

func (w *window) initKeyboard() error {
	conn := w.conn

	ext, err := x.QueryExtension(conn, 9, "XKEYBOARD").Reply()
	if err != nil {
		return err
	}

	if !ext.Present {
		return errors.New("desktop requires XKB")
	}

	w.xkb = ext.MajorOpcode

	use := make([]byte, 8)
	xgb.Put16(use[4:], 1)

	result, err := w.keyboardRequest(use)
	if err != nil {
		return err
	}

	if len(result) < 32 || result[1] == 0 {
		return errors.New("XKB 1.0 unavailable")
	}

	// An XKB-aware client no longer gets all core MappingNotify events.
	// Subscribe before mapping the window, like the generated xgb extensions.
	xgb.NewEventFuncs[int(ext.FirstEvent)] = func([]byte) xgb.Event {
		return x.MappingNotifyEvent{Request: x.MappingKeyboard}
	}

	events := make([]byte, 16)
	events[0] = w.xkb
	events[1] = 1 // SelectEvents
	xgb.Put16(events[2:], 4)
	xgb.Put16(events[4:], 0x100)
	xgb.Put16(events[6:], 3) // NewKeyboardNotify and MapNotify
	xgb.Put16(events[10:], 3)
	xgb.Put16(events[12:], 3) // key types and symbols
	xgb.Put16(events[14:], 3)

	cookie := conn.NewCookie(true, false)
	conn.NewRequest(events, cookie)

	err = cookie.Check()
	if err != nil {
		return err
	}

	return w.loadKeys()
}

func (w *window) keyboardRequest(data []byte) ([]byte, error) {
	data[0] = w.xkb
	xgb.Put16(data[2:], uint16(len(data)/4))

	cookie := w.conn.NewCookie(true, true)
	w.conn.NewRequest(data, cookie)

	return cookie.Reply()
}

func (w *window) loadKeys() error {
	get := make([]byte, 28)
	get[1] = 8                // GetMap
	xgb.Put16(get[4:], 0x100) // core keyboard
	xgb.Put16(get[6:], 3)     // all key types and symbols

	data, err := w.keyboardRequest(get)
	if err != nil {
		return err
	}

	keys, err := parseKeymap(data)
	if err != nil {
		return err
	}

	w.keys = keys

	return nil
}

func parseKeymap(data []byte) (*keymap, error) {
	invalid := errors.New("invalid XKB keyboard map")

	if len(data) < 40 || xgb.Get16(data[12:])&3 != 3 {
		return nil, invalid
	}

	types := int(data[15])
	first := int(data[17])
	count := int(data[20])

	if first+count > 256 || count == 0 || types == 0 {
		return nil, invalid
	}

	data = data[40:]
	keys := new(keymap)

	for i := range types {
		if len(data) < 8 {
			return nil, invalid
		}

		n := int(data[5])
		length := 8 + n*8

		if data[6] != 0 {
			length += 4 * n
		}

		if len(data) < length {
			return nil, invalid
		}

		t := keyType{data[0], make(map[byte]byte, n)}

		for j := range n {
			entry := data[8+8*j:]
			if entry[0] != 0 {
				t.levels[entry[1]] = entry[2]
			}
		}

		keys.types[i] = t
		data = data[length:]
	}

	for i := range count {
		if len(data) < 8 {
			return nil, invalid
		}

		k := &keys.symbols[first+i]
		copy(k.types[:], data[:4])

		k.groups = data[4]
		k.width = data[5]
		n := int(xgb.Get16(data[6:]))

		if n*4 > len(data)-8 || k.groups&15 > 4 || n != int(k.groups&15)*int(k.width) {
			return nil, invalid
		}

		k.syms = data[8 : 8+n*4]
		data = data[8+n*4:]
	}

	return keys, nil
}

func (m *keymap) lookup(code x.Keycode, state uint16) uint32 {
	k := m.symbols[code]
	groups := k.groups & 15

	if groups == 0 || k.width == 0 {
		return 0
	}

	group := byte(state>>13) & 3
	if group >= groups {
		switch k.groups & 0xc0 {
		case 0x40:
			group = groups - 1
		case 0x80:
			group = (k.groups >> 4) & 3
			if group >= groups {
				group = 0
			}
		default:
			group %= groups
		}
	}

	t := m.types[k.types[group]]

	level := t.levels[byte(state)&t.mask]
	if level >= k.width {
		return 0
	}

	index := 4 * (int(group)*int(k.width) + int(level))
	sym := xgb.Get32(k.syms[index:])

	// Level switches have already been applied to the symbol. Do not
	// make the remote keyboard apply its own layout a second time.
	switch sym {
	case 0xfe03, 0xfe11, 0xff7e:
		return 0
	}

	return sym
}

func (w *window) key(code x.Keycode, state uint16, down bool) event {
	sym := w.held[code]

	if down {
		if sym == 0 {
			sym = w.keys.lookup(code, state)
			w.held[code] = sym
		}
	} else {
		w.held[code] = 0
	}

	return event{kind: keyboard, down: down, key: sym}
}
