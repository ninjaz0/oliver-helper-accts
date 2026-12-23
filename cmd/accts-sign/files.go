package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// save writes a file completely and makes sure that it is on the disk. A
// variable, so that tests can let the disk fail.
var save = func(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// writeWhole puts a file into place at once. A failure or a crash leaves at most
// a temporary file with another name, never a part of this one.
func writeWhole(name string, data []byte, mode os.FileMode, replace bool) error {
	f, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := errors.Join(f.Chmod(mode), save(f, data), f.Close()); err != nil {
		return err
	}
	if replace {
		return os.Rename(tmp, name)
	}
	// Unlike a rename, a link never takes the place of another file.
	err = os.Link(tmp, name)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	// The disk may not know links, such as a USB stick.
	if _, e := os.Lstat(name); !errors.Is(e, fs.ErrNotExist) {
		return &fs.PathError{Op: "create", Path: name, Err: fs.ErrExist}
	}
	return os.Rename(tmp, name)
}
