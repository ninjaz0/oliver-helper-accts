package agent

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"testing"
)

func TestIsConsolePE(t *testing.T) {
	for _, magic := range []uint16{0x10b, 0x20b} {
		image := make([]byte, 512)
		copy(image, "MZ")
		binary.LittleEndian.PutUint32(image[60:], 128)
		copy(image[128:], "PE\x00\x00")
		binary.LittleEndian.PutUint16(image[148:], 224)
		binary.LittleEndian.PutUint16(image[152:], magic)
		binary.LittleEndian.PutUint16(image[220:], pe.IMAGE_SUBSYSTEM_WINDOWS_GUI)
		if isConsolePE(bytes.NewReader(image)) {
			t.Fatal("ignored running desktop app")
		}
		binary.LittleEndian.PutUint16(image[220:], pe.IMAGE_SUBSYSTEM_WINDOWS_CUI)
		if !isConsolePE(bytes.NewReader(image)) {
			t.Fatal("blocked on CLI")
		}
		if isConsolePE(bytes.NewReader(image[:221])) {
			t.Fatal("ignored unknown executable")
		}
	}
}
