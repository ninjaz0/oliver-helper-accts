//go:build darwin || linux

package appinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var errStep = errors.New("operation failed")

func mustPlace(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s still there: %v", path, err)
	}
}

func unchanged(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s changed: %q, %v", path, got, err)
	}
}

// Keep the mounted image and a partial copy on disk so a fresh process can
// recover them. All paths, including the lookup, stay under root.
func fakePlacer(t *testing.T, root string, at func(string) error) *placer {
	t.Helper()
	m := newPlacer(root)
	m.dirs = []string{filepath.Join(root, "system"), filepath.Join(root, "user")}
	if at == nil {
		at = func(string) error { return nil }
	}
	m.attach = func(_ context.Context, image, mount string) error {
		unchanged(t, image, "image")
		absent(t, mount)
		makeApp(t, filepath.Join(mount, appName), BundleID)
		return at("attach")
	}
	m.detach = func(ctx context.Context, mount string, force bool) error {
		end, ok := ctx.Deadline()
		if !ok || time.Until(end) > 20*time.Second || ctx.Err() != nil || mount != filepath.Join(root, "mnt") {
			t.Fatal("bad detach", mount, ctx)
		}
		step := "eject"
		if !exists(mount) {
			step = "sweep"
		}
		if force {
			step = "force"
		}
		if err := at(step); err != nil {
			return err
		}
		return os.RemoveAll(mount)
	}
	m.checkImage = func(context.Context, string) error { return at("image") }
	m.verify = func(_ context.Context, app string) error {
		if filepath.Dir(app) == m.mount {
			return at("source")
		}
		return at("copy signature")
	}
	m.free = func(string) (int64, error) { return 1 << 32, at("space") }
	m.mkdir = func(path string, mode os.FileMode) error {
		step := "mkdir"
		if mode == 0755 {
			step = "home"
		}
		if err := at(step); err != nil {
			return err
		}
		return os.Mkdir(path, mode)
	}
	m.copyApp = func(ctx context.Context, src, dst string) error {
		if err := at("stage"); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st, err := os.Stat(filepath.Dir(dst))
		if err != nil || st.Mode().Perm() != 0700 {
			t.Fatal("copy outside private directory", dst, err)
		}
		mustPlace(t, os.Mkdir(dst, 0755))
		if err := at("partial copy"); err != nil {
			return err
		}
		mustPlace(t, os.CopyFS(dst, os.DirFS(src)))
		return at("copy")
	}
	m.find = func() Found {
		if at("find") != nil {
			return Found{State: Unknown}
		}
		return Found{State: Missing}
	}
	m.rename = func(src, dst string) error {
		if err := at("rename"); err != nil {
			return err
		}
		if err := renameExclusive(src, dst); err != nil {
			return err
		}
		return at("published")
	}
	return m
}

func setupPlace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustPlace(t, os.Mkdir(filepath.Join(root, "system"), 0755))
	mustPlace(t, os.WriteFile(filepath.Join(root, "system", "Other.app"), []byte("other"), 0644))
	mustPlace(t, os.WriteFile(filepath.Join(root, imageName), []byte("image"), 0600))
	return root
}

func cleanPlace(t *testing.T, m *placer) {
	t.Helper()
	absent(t, m.mount)
	for _, dir := range m.dirs {
		absent(t, m.stage(dir))
	}
	unchanged(t, filepath.Join(m.dirs[0], "Other.app"), "other")
	unchanged(t, filepath.Join(filepath.Dir(m.mount), imageName), "image")
}

func installFake(t *testing.T, ctx context.Context, m *placer) (Found, error) {
	t.Helper()
	f, err := m.install(ctx, filepath.Join(filepath.Dir(m.mount), imageName))
	cleanPlace(t, m)
	if err != nil {
		if f != (Found{}) {
			t.Fatal("found on failure", f)
		}
		return f, err
	}
	b := readBundle(f.Path)
	if err != nil || b.id != BundleID || f.State != Installed || f.Name != "ChatGPT" || f.Version != b.version {
		t.Fatalf("bad result %+v, %+v, %v", f, b, err)
	}
	return f, nil
}

func TestPlace(t *testing.T) {
	for _, name := range []string{"normal", "permission", "classic", "both taken", "both unwritable", "link", "source", "copy signature", "policy", "full", "full during copy", "user installed", "staged found", "race"} {
		t.Run(name, func(t *testing.T) {
			root := setupPlace(t)
			m := fakePlacer(t, root, nil)
			first, second := filepath.Join(m.dirs[0], appName), filepath.Join(m.dirs[1], appName)
			want := first
			var wantErr error
			switch name {
			case "permission", "both unwritable":
				m.mkdir = func(p string, mode os.FileMode) error {
					if filepath.Dir(p) == m.dirs[0] || name == "both unwritable" {
						return os.ErrPermission
					}
					return os.Mkdir(p, mode)
				}
				want = second
				if name == "both unwritable" {
					wantErr = os.ErrPermission
				}
			case "classic", "both taken":
				makeApp(t, first, "com.openai.chat")
				want = second
				if name == "both taken" {
					mustPlace(t, os.Mkdir(m.dirs[1], 0755))
					mustPlace(t, os.Symlink("missing", second))
					wantErr = errTaken
				}
			case "link":
				m.attach = func(_ context.Context, _, mount string) error {
					mustPlace(t, os.Mkdir(mount, 0700))
					return os.Symlink(m.dirs[0], filepath.Join(mount, appName))
				}
				m.verify = func(context.Context, string) error { t.Fatal("verified a link"); return nil }
				wantErr = errBroken
			case "source", "copy signature", "policy":
				wantErr = errBroken
				if name == "policy" {
					wantErr = errPolicy
				}
				m.verify = func(_ context.Context, path string) error {
					if name == "copy signature" && filepath.Dir(path) == m.mount {
						return nil
					}
					return wantErr
				}
			case "full", "full during copy":
				m.free = func(dir string) (int64, error) {
					if name == "full during copy" && !exists(m.stage(dir)) {
						return 1 << 32, nil
					}
					return reserve - 20, nil
				}
				m.copyApp = func(_ context.Context, _, dst string) error {
					if name == "full" {
						t.Fatal("copied to full disk")
					}
					mustPlace(t, os.Mkdir(dst, 0700))
					mustPlace(t, os.WriteFile(filepath.Join(dst, "part"), []byte("part"), 0600))
					return syscall.ENOSPC
				}
				missing := int64(len(plist) - len("%ID%") + len(BundleID) + 20)
				if name == "full during copy" {
					missing -= 4
				}
				wantErr = errSpace{missing}
			case "user installed":
				want = filepath.Join(root, "elsewhere", appName)
				m.find = func() Found {
					makeApp(t, want, BundleID)
					return findBundle([]string{want}, nil, anywhere)
				}
			case "staged found":
				m.find = func() Found {
					return findBundle([]string{filepath.Join(m.stage(m.dirs[0]), appName)}, nil, anywhere)
				}
			case "race":
				m.rename = func(src, dst string) error {
					mustPlace(t, os.Mkdir(dst, 0755))
					return renameExclusive(src, dst)
				}
				wantErr = errTaken
			}
			got, err := installFake(t, t.Context(), m)
			if !errors.Is(err, wantErr) || err == nil && got.Path != want {
				t.Fatalf("got %+v, %v; want %s, %v", got, err, want, wantErr)
			}
			switch name {
			case "classic", "both taken":
				unchanged(t, filepath.Join(first, "Contents", "Info.plist"), strings.Replace(plist, "%ID%", "com.openai.chat", 1))
				if name == "both taken" {
					if p, err := os.Readlink(second); err != nil || p != "missing" {
						t.Fatal("lost link", p, err)
					}
				}
			case "race":
				if files, err := os.ReadDir(first); err != nil || len(files) != 0 {
					t.Fatal("overwrote destination", files, err)
				}
			default:
				if err != nil || want != first {
					absent(t, first)
				}
			}
		})
	}
}

var placeSteps = []string{"sweep", "attach", "image", "source", "space", "home", "mkdir", "stage", "partial copy", "copy", "copy signature", "find", "rename", "published", "eject", "force"}

func reachStep(step, op string) error {
	if step == "home" && op == "mkdir" {
		return os.ErrPermission
	}
	if step == "image" && op == "attach" || step == "force" && op == "eject" {
		return errStep
	}
	return nil
}

func TestPlaceInterrupted(t *testing.T) {
	for _, how := range []string{"fail", "cancel"} {
		for _, step := range placeSteps {
			// Force failing too is a double failure, tested separately.
			if how == "fail" && (step == "published" || step == "force") {
				continue
			}
			t.Run(how+"/"+step, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				root := setupPlace(t)
				hit := false
				m := fakePlacer(t, root, func(op string) error {
					if step != op {
						return reachStep(step, op)
					}
					hit = true
					if how == "cancel" {
						cancel()
						if step != "rename" {
							return nil
						}
					}
					return errStep
				})
				if step == "space" || step == "mkdir" {
					m.dirs = m.dirs[:1]
				}
				_, err := installFake(t, ctx, m)
				if !hit {
					t.Fatal("missed step")
				}
				dst := filepath.Join(m.dirs[0], appName)
				if step == "eject" || step == "force" || step == "published" || step == "sweep" && how == "fail" {
					mustPlace(t, err)
					unchanged(t, filepath.Join(dst, "Contents", "Info.plist"), strings.Replace(plist, "%ID%", BundleID, 1))
					return
				}
				absent(t, dst)
				absent(t, filepath.Join(root, "user", appName))
				want := errStep
				if how == "cancel" {
					want = context.Canceled
				} else if step == "image" {
					want = errBroken
				} else if step == "find" {
					if err == nil || errors.Is(err, errBroken) || errors.Is(err, errTaken) {
						t.Fatal(err)
					}
					return
				}
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			})
		}
	}
}

func TestPlaceBothEjectsFail(t *testing.T) {
	root := setupPlace(t)
	var attempts []string
	m := fakePlacer(t, root, func(op string) error {
		if op == "eject" || op == "force" {
			attempts = append(attempts, op)
			return errStep
		}
		return nil
	})
	f, err := m.install(t.Context(), filepath.Join(root, imageName))
	mustPlace(t, err)
	if strings.Join(attempts, ",") != "eject,force" || !exists(m.mount) || !exists(f.Path) {
		t.Fatal(attempts, f)
	}
	m = fakePlacer(t, root, nil)
	m.sweep()
	cleanPlace(t, m)
	if !exists(f.Path) {
		t.Fatal("lost installed application")
	}
}

// Exit without running defers, including after the atomic rename.
func TestPlaceCrash(t *testing.T) {
	if root := os.Getenv("ACCTS_PLACE_CRASH_ROOT"); root != "" {
		step := os.Getenv("ACCTS_PLACE_CRASH_STEP")
		m := fakePlacer(t, root, func(op string) error {
			if op == step {
				os.Exit(17)
			}
			return reachStep(step, op)
		})
		_, err := m.install(t.Context(), filepath.Join(root, imageName))
		t.Fatal("missed crash", err)
	}
	for _, step := range placeSteps {
		t.Run(step, func(t *testing.T) {
			root := setupPlace(t)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPlaceCrash$")
			cmd.Env = append(os.Environ(), "ACCTS_PLACE_CRASH_ROOT="+root, "ACCTS_PLACE_CRASH_STEP="+step)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 17 {
				t.Fatalf("child: %v, %s", err, out)
			}
			m := fakePlacer(t, root, nil)
			m.sweep()
			cleanPlace(t, m)
			dst := filepath.Join(m.dirs[0], appName)
			if step == "published" || step == "eject" || step == "force" {
				// Startup detects the complete application and skips reinstalling.
				if f := findBundle([]string{dst}, nil, anywhere); f.State != Installed {
					t.Fatal(f)
				}
				return
			}
			absent(t, dst)
			_, err = installFake(t, t.Context(), m)
			mustPlace(t, err)
		})
	}
}

func TestSweep(t *testing.T) {
	root := setupPlace(t)
	m := fakePlacer(t, root, nil)
	p := m.stage(m.dirs[0])
	other := p + "-old"
	mustPlace(t, os.Mkdir(other, 0700))
	mustPlace(t, os.Symlink(other, p))
	m.sweep()
	if dest, err := os.Readlink(p); err != nil || dest != other || !exists(other) {
		t.Fatal("lost link or similar name")
	}
	mustPlace(t, os.Remove(p))
	m.uid++ // The directory has the expected name but belongs to another uid.
	foreign := m.stage(m.dirs[0])
	mustPlace(t, os.Mkdir(foreign, 0700))
	m.sweep()
	if !exists(foreign) {
		t.Fatal("deleted another user's directory")
	}
	m.uid--
	mustPlace(t, os.Mkdir(p, 0700))
	mustPlace(t, os.Symlink(other, filepath.Join(p, appName)))
	m.sweep()
	absent(t, p)
	if !exists(other) || !exists(foreign) {
		t.Fatal("unrelated directories removed")
	}
}

func TestAssessment(t *testing.T) {
	for _, tc := range []struct {
		code int
		out  string
		want error
	}{
		{0, "fake.app: accepted\nsource=Notarized Developer ID\n", nil},
		{3, "fake.app: rejected\nsource=Notarized Developer ID\norigin=Developer ID Application: Example", errPolicy},
		{3, "fake.app: rejected\nsource=Unnotarized Developer ID", errBroken},
		{3, "fake.app: rejected\nsource=Notarized Developer ID (revoked)", errBroken},
		{3, "fake.app: rejected\n", errBroken},
		{3, "fake.app: rejected\nsource=Developer ID\noverride=security disabled\n", nil},
		{3, "fake.app: rejected\norigin=override=security disabled", errBroken},
	} {
		if got := assessment(tc.code, tc.out); !errors.Is(got, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.out, got, tc.want)
		}
	}
	for _, code := range []int{-1, 1, 2, 4} {
		if err := assessment(code, "override=security disabled"); err == nil || errors.Is(err, errBroken) || errors.Is(err, errPolicy) {
			t.Errorf("status %d: %v", code, err)
		}
	}
}

func TestOurs(t *testing.T) {
	m := &placer{uid: 501}
	if p := filepath.Join(m.stage("/Applications"), appName); !ours(p) || ours("/Applications/"+appName) {
		t.Fatal(p)
	}
}

func TestEnoughSpace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "there")
	if err := enoughSpace(dir, 1<<62); !errors.As(err, new(errSpace)) {
		t.Fatal(err)
	}
	if err := enoughSpace(dir, 1); err != nil {
		t.Fatal(err)
	}
}
