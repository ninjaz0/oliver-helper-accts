package agent

import (
	"debug/pe"
	"encoding/binary"
	"io"
)

// Both the Windows desktop and CLI ship as Codex.exe. Read only the DOS,
// COFF and optional header prefixes. Only a confirmed console executable
// may be ignored when deciding whether it is safe to replace a login.
func isConsolePE(image io.ReaderAt) bool {
	var dos [64]byte
	if _, err := image.ReadAt(dos[:], 0); err != nil || string(dos[:2]) != "MZ" {
		return false
	}
	le := binary.LittleEndian
	offset := int64(le.Uint32(dos[60:]))
	// Both PE32 and PE32+ put Subsystem 68 bytes into the optional header.
	const prefix = 4 + 20 // signature followed by COFF file header
	var header [prefix + 70]byte
	if _, err := image.ReadAt(header[:], offset); err != nil || string(header[:4]) != "PE\x00\x00" || le.Uint16(header[20:]) < 70 {
		return false
	}
	magic := le.Uint16(header[prefix:])
	return (magic == 0x10b || magic == 0x20b) && le.Uint16(header[prefix+68:]) == pe.IMAGE_SUBSYSTEM_WINDOWS_CUI
}
