package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// checkContents unpacks a release the way a client does. The digests of the
// hosted files alone do not tell whether anything can be made of them.
//
// previous is the folder that accts-release got as -prev-dir. Without the
// programs in there nobody can say whether a patch gives the right file.
func (t tool) checkContents(dir, previous string, r *update.Release) error {
	if r.MacOS != nil {
		if err := t.checkBundle(dir, previous, "OliverACCTS.app", "Contents/MacOS/OliverACCTS", r.MacOS); err != nil {
			return fmt.Errorf("Mac: %w", err)
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if b := r.Windows[arch]; b != nil {
			if err := t.checkBundle(dir, previous, "windows-"+arch, update.WindowsProgram, b); err != nil {
				return fmt.Errorf("Windows %s: %w", arch, err)
			}
		}
	}
	return nil
}

func (t tool) checkBundle(dir, previous, folder, program string, b *update.BundleRelease) error {
	for _, f := range b.Files {
		data, err := unpack(filepath.Join(dir, "files", f.GzSHA256+".gz"), f)
		if err != nil {
			return err
		}
		// Packed with other keys than those of this tool, the clients would never
		// take another update. The helper of the Mac carries them as well.
		if f.Path == program || f.Path == "Contents/Helpers/accts-agent" || update.HasEmbeddedKeys(data) {
			if err := update.CheckEmbeddedKeys(data, t.keys); err != nil {
				return fmt.Errorf("%s %w，请用同一份源码重新构建和打包", f.Path, err)
			}
		}
	}
	for _, d := range b.Deltas {
		if previous == "" {
			return errors.New("这个版本带有增量，需要用 -prev-dir 指定打包时用的旧版本目录")
		}
		// Match the packer's version directories and the download route.
		source := update.ReleaseManifest{Version: d.FromVersion}
		if !update.IsSafeArtifactName(strings.ReplaceAll(d.FromVersion, "+", "_")) || source.Validate() != nil || !strings.HasSuffix(d.PatchURL, ".oad") {
			return fmt.Errorf("%s 增量条目无效", d.Path)
		}
		if err := checkDelta(dir, filepath.Join(previous, d.FromVersion, folder, filepath.FromSlash(d.Path)), d); err != nil {
			return fmt.Errorf("%s 从 %s 的增量: %w", d.Path, d.FromVersion, err)
		}
	}
	return nil
}

func unpack(name string, f update.FileArtifact) ([]byte, error) {
	bad := fmt.Errorf("%s 解压后与发布信息不符", f.Path)
	packed, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer packed.Close()
	// Check the exact bytes we unpack, including when multiple platforms
	// refer to the same object with different metadata.
	h := sha256.New()
	limit := &io.LimitedReader{R: packed, N: f.GzSize + 1}
	z, err := gzip.NewReader(io.TeeReader(limit, h))
	if err != nil {
		return nil, bad
	}
	defer z.Close()
	data, err := io.ReadAll(io.LimitReader(z, f.Size+1))
	if err != nil || int64(len(data)) != f.Size || digest(data) != f.SHA256 ||
		limit.N != 1 || hex.EncodeToString(h.Sum(nil)) != f.GzSHA256 {
		return nil, bad
	}
	return data, nil
}

func checkDelta(dir, source string, d update.DeltaArtifact) error {
	old, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("读不到旧文件: %w", err)
	}
	if digest(old) != d.SourceSHA256 {
		return errors.New("旧文件与发布信息不符")
	}
	file, err := os.Open(filepath.Join(dir, "deltas", filepath.Base(strings.TrimPrefix(d.PatchURL, "/downloads/deltas/"))))
	if err != nil {
		return err
	}
	defer file.Close()
	patch, err := io.ReadAll(io.LimitReader(file, d.PatchSize+1))
	if err != nil {
		return err
	}
	if int64(len(patch)) != d.PatchSize || digest(patch) != d.PatchSHA256 {
		return errors.New("增量文件与发布信息不符")
	}
	got, err := update.ApplyDelta(old, patch)
	if err != nil || digest(got) != d.TargetSHA256 {
		return errors.New("还原不出新文件")
	}
	return nil
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
