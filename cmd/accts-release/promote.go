package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func previous(out string) (*update.ReleaseManifest, error) {
	p, exists, err := update.SafeJoin(out, update.ManifestFile)
	if err != nil || !exists {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, update.MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > update.MaxManifestBytes {
		return nil, errors.New("现有清单超限")
	}
	var m update.ReleaseManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, m.Validate()
}

// A hard link publishes a complete file without replacing any existing name.
// A failed transaction can leave unreferenced immutable objects, never a
// partially updated prior release. The manifest rename is the sole commit.
func promote(stage, out string, m update.ReleaseManifest, self *update.Release, implicitTime bool) error {
	raw, err := m.MarshalForPublish()
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(stage, update.ManifestFile), raw, 0644); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	lock, err := lockRelease(out)
	if err != nil {
		return err
	}
	defer lock.Close()
	old, err := previous(out)
	if err != nil {
		return fmt.Errorf("读取原发布版本: %w", err)
	}
	retry := false
	if old != nil {
		switch update.CompareReleases(m, *old) {
		case -1:
			return fmt.Errorf("拒绝回退至 %s build %d", m.Version, m.Build)
		case 0:
			if implicitTime {
				m.PublishedAt = old.PublishedAt
				if self != nil {
					self.PublishedAt = old.PublishedAt
				}
			}
			if !reflect.DeepEqual(*old, m) {
				return fmt.Errorf("%s build %d 已发布，不能改变内容", m.Version, m.Build)
			}
			retry = true
		}
	}
	objects := m.Objects()
	if self != nil {
		objects = append(objects, self.Objects()...)
	}
	for _, obj := range objects {
		dst, exists, err := update.SafeJoin(out, obj.Name)
		if err != nil {
			return err
		}
		if !exists {
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return err
			}
			src := filepath.Join(stage, filepath.FromSlash(obj.Name))
			if err := os.Link(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		hash, size, err := update.HashFile(dst)
		if err != nil {
			return err
		}
		if hash != obj.SHA256 || size != obj.Size {
			return fmt.Errorf("制品 %s 摘要或大小不符，拒绝覆盖", obj.Name)
		}
	}
	if self != nil {
		raw, err := json.MarshalIndent(self, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(out, selfUpdateFile(self.Build)), append(raw, '\n'), 0644); err != nil {
			return err
		}
	}
	if retry {
		return nil
	}
	return os.Rename(filepath.Join(stage, update.ManifestFile), filepath.Join(out, update.ManifestFile))
}
