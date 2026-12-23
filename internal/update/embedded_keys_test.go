package update

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestEmbeddedReleaseKeys(t *testing.T) {
	key := func(name string, seed byte) ReleaseKey {
		raw := bytes.Repeat([]byte{seed}, 32)
		return ReleaseKey{name, raw}
	}
	want := []ReleaseKey{key("main", 1), key("backup", 2)}
	list := func(keys ...ReleaseKey) string {
		var b strings.Builder
		b.WriteString("\x00\x01# comment\n")
		for _, k := range keys {
			b.WriteString(k.String() + "\n")
		}
		b.WriteString("next string")
		return b.String()
	}
	good := list(want...)
	// A universal program for macOS: a header, then one program per processor.
	fat := func(slices ...string) string {
		head := binary.BigEndian.AppendUint32(nil, 0xcafebabe)
		head = binary.BigEndian.AppendUint32(head, uint32(len(slices)))
		at := 4096
		var body []byte
		for i, s := range slices {
			for _, v := range []uint32{uint32(0x01000007 + 5*i), 3, uint32(at + len(body)), uint32(len(s)), 0} {
				head = binary.BigEndian.AppendUint32(head, v)
			}
			body = append(body, s...)
		}
		return string(append(head, make([]byte, at-len(head))...)) + string(body)
	}
	for _, p := range []string{good, good + good, fat(good, good), list(want[1], want[0]),
		strings.ReplaceAll(good, "\n", "\r\n"), strings.ReplaceAll(good, " ", "\t")} {
		if err := CheckEmbeddedKeys([]byte(p), want); err != nil {
			t.Error(err)
		}
	}
	other := key("main", 9)
	for name, p := range map[string]string{
		"none":                             "a program",
		"one missing":                      list(want[0]),
		"another main key":                 list(other, want[1]),
		"extra key with different spacing": good + "\nspare2\t" + strings.TrimPrefix(other.String(), "main ") + "\r\n",
		"a third key":                      good + list(key("spare", 3)),
		"both the old and the new":         good + list(other, want[1]),
		"swapped names":                    list(ReleaseKey{"backup", want[0].Public}, ReleaseKey{"main", want[1].Public}),
		"one processor without":            fat(good, "a program"),
		"one processor with other":         fat(good, list(other, want[1])),
	} {
		if CheckEmbeddedKeys([]byte(p), want) == nil {
			t.Error("accepted:", name)
		}
	}
}
