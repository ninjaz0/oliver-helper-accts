package update

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// A client carries the text of release_keys.txt, see BuiltinKeys. The lines can
// be found in its program without running it.
var embeddedKey = regexp.MustCompile(`(?:^|\n)[ \t]*([A-Za-z0-9_-]+)[ \t]+([A-Za-z0-9+/]{43}=)[ \t]*\r?(?:\n|$)`)

func embeddedKeys(program []byte) []string {
	found := map[string]bool{}
	for len(program) > 0 {
		m := embeddedKey.FindSubmatchIndex(program)
		if m == nil {
			break
		}
		found[string(program[m[2]:m[3]])+" "+string(program[m[4]:m[5]])] = true
		program = program[m[5]:] // The end of this line may begin the next one.
	}
	return slices.Sorted(maps.Keys(found))
}

// processors splits a universal program for macOS. Each processor runs its own
// part, and each of them has keys of its own.
func processors(program []byte) ([][]byte, error) {
	if len(program) < 8 || binary.BigEndian.Uint32(program) != 0xcafebabe {
		return [][]byte{program}, nil
	}
	n := binary.BigEndian.Uint32(program[4:])
	if n == 0 || n > 8 || len(program) < 8+20*int(n) {
		return nil, errors.New("通用程序格式无效")
	}
	var parts [][]byte
	for i := range int(n) {
		arch := program[8+20*i:]
		at, size := uint64(binary.BigEndian.Uint32(arch[8:])), uint64(binary.BigEndian.Uint32(arch[12:]))
		if at+size > uint64(len(program)) {
			return nil, errors.New("通用程序格式无效")
		}
		parts = append(parts, program[at:at+size])
	}
	return parts, nil
}

// HasEmbeddedKeys reports whether a file carries any release keys.
func HasEmbeddedKeys(file []byte) bool { return embeddedKey.Match(file) }

// CheckEmbeddedKeys makes sure that a program trusts exactly these keys, on
// every processor. With others it would refuse the update signed for it, or
// accept one that somebody else has signed.
func CheckEmbeddedKeys(program []byte, keys []ReleaseKey) error {
	var want []string
	for _, k := range keys {
		want = append(want, k.String())
	}
	slices.Sort(want)
	parts, err := processors(program)
	if err != nil {
		return err
	}
	for _, p := range parts {
		switch have := embeddedKeys(p); {
		case len(have) == 0:
			return errors.New("没有内置发布公钥")
		case !slices.Equal(have, want):
			return fmt.Errorf("内置的发布公钥与当前源码的不一致（%d 把，应为 %d 把）", len(have), len(want))
		}
	}
	return nil
}
