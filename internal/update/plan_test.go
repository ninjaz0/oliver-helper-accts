package update

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestCompareVersionsAndIsNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.3.0", "1.2.9", 1},
		{"1.2.0", "1.2", 0},
		{"v1.10.0", "1.9.9", 1},
		{"1.3.0-beta", "1.3.0", -1},
		{"1.3.0", "1.3.0-rc1", 1},
		{"2.0.0", "garbage", 1},
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Fatalf("CompareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
	rel := ReleaseManifest{Version: "1.3.0", Build: 130}
	if !IsNewer("1.2.0", 120, rel) || !IsNewer("1.3.0", 129, rel) || !IsNewer("", 0, rel) {
		t.Fatal("expected newer")
	}
	if IsNewer("1.3.0", 130, rel) || IsNewer("1.4.0", 1, rel) || IsNewer("1.2.0", 0, ReleaseManifest{Version: "bogus"}) {
		t.Fatal("expected not newer")
	}
}

func TestValidateBundlePath(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "../x", "Contents/../../x", "Contents//MacOS", "Contents/./x", "a\\b", "Contents/MacOS/", "."} {
		if ValidateBundlePath(bad) == nil {
			t.Fatalf("path %q should be rejected", bad)
		}
	}
	if err := ValidateBundlePath("Contents/MacOS/OliverACCTS"); err != nil {
		t.Fatal(err)
	}
}

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

func TestPlanBundleUpdate(t *testing.T) {
	app := filepath.Join(t.TempDir(), "OliverACCTS.app")
	write := func(rel string, b []byte) {
		p := filepath.Join(app, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldBin := pseudoBinary(5, 512<<10)
	newBin := append(append([]byte(nil), oldBin[:200000]...), append([]byte("patched!"), oldBin[200000:]...)...)
	plist := []byte("<plist>1.3.0</plist>")
	icon := pseudoBinary(6, 20000)
	write("Contents/MacOS/OliverACCTS", oldBin)
	write("Contents/Info.plist", []byte("<plist>1.2.0</plist>"))
	write("Contents/Resources/AppIcon.icns", icon)

	patch, err := CreateDelta(oldBin, newBin)
	if err != nil {
		t.Fatal(err)
	}
	art := func(rel string, b []byte) FileArtifact {
		z := gz(t, b)
		return FileArtifact{Path: rel, SHA256: sum(b), Size: int64(len(b)), Mode: 0o644, GzURL: "/downloads/files/" + sum(z) + ".gz", GzSHA256: sum(z), GzSize: int64(len(z))}
	}
	m := ReleaseManifest{
		Version: "1.3.0", Build: 130,
		DMG: &DMGArtifact{Filename: "OliverACCTS-1.3.0.dmg", URL: "/downloads/OliverACCTS-1.3.0.dmg", SHA256: sum([]byte("dmg")), Size: 5 << 20},
		MacOS: &BundleRelease{
			Files: []FileArtifact{art("Contents/MacOS/OliverACCTS", newBin), art("Contents/Info.plist", plist), art("Contents/Resources/AppIcon.icns", icon), art("Contents/Helpers/accts-agent", []byte("helper"))},
			Deltas: []DeltaArtifact{{
				FromVersion: "1.2.0", Path: "Contents/MacOS/OliverACCTS", SourceSHA256: sum(oldBin), TargetSHA256: sum(newBin),
				PatchURL: "/downloads/deltas/x.oad", PatchSHA256: sum(patch), PatchSize: int64(len(patch)),
			}},
		},
	}
	plan, err := PlanBundleUpdate(app, m)
	if err != nil {
		t.Fatal(err)
	}
	if plan.UnchangedCount != 1 || plan.DeltaCount != 1 || plan.FullFileCount != 2 || !plan.IsIncremental {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	want := int64(len(patch)) + m.MacOS.Files[1].GzSize + m.MacOS.Files[3].GzSize
	if plan.DownloadBytes != want || plan.FullDMGBytes != 5<<20 {
		t.Fatalf("download=%d want %d full=%d", plan.DownloadBytes, want, plan.FullDMGBytes)
	}

	// A symlinked component is never trusted: the file is downloaded in full.
	t.Run("symlink", func(t *testing.T) {
		if err := os.Remove(filepath.Join(app, "Contents/Resources/AppIcon.icns")); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "icon")
		_ = os.WriteFile(outside, icon, 0o644)
		testutil.Symlink(t, outside, filepath.Join(app, "Contents/Resources/AppIcon.icns"))
		plan, err := PlanBundleUpdate(app, m)
		if err != nil || plan.UnchangedCount != 0 || plan.FullFileCount != 3 {
			t.Fatalf("symlinked file must not count as unchanged: %+v err=%v", plan, err)
		}
	})

	// Traversal in the manifest is rejected outright.
	bad := m
	bad.MacOS = &BundleRelease{Files: []FileArtifact{art("../evil", []byte("x"))}}
	if _, err := PlanBundleUpdate(app, bad); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected traversal rejection, got %v", err)
	}
	if _, err := PlanBundleUpdate(app, ReleaseManifest{Version: "1.3.0"}); !errors.Is(err, ErrNoBundleRelease) {
		t.Fatalf("expected ErrNoBundleRelease, got %v", err)
	}
}

func TestReleaseSemVerOrder(t *testing.T) {
	versions := []string{"0.5.1-rc.2", "0.5.1-rc.10", "0.5.1-rc.10.1", "0.5.1-rc.9999999999999999999999999", "0.5.1-rc.a", "0.5.1", "9999999999999999999999999.0.0"}
	for i, x := range versions {
		for j, y := range versions {
			if CompareVersions(x, y) != cmp.Compare(i, j) {
				t.Fatalf("bad order %s %s", x, y)
			}
		}
	}
	for _, v := range []string{"1", "1.0", "v1.0.0", "1.02.0", "0.0.0-01", "1.2.3-rc..2", "1.2.3+", "1.2.3-a_b", " 1.2.3"} {
		if IsSemVer(v) {
			t.Errorf("accepted %s", v)
		}
	}
	if !IsSemVer("1.0.0-rc-1+prod.00") || CompareVersions("1.0.0+abc", "1.0.0+def") != 0 || !IsNewer("1.0.0+abc", 1, ReleaseManifest{Version: "1.0.0+def", Build: 2}) {
		t.Fatal("metadata precedence")
	}
}
