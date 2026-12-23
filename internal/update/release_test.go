package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func testKey(name string, seed byte) (ReleaseKey, ed25519.PrivateKey) {
	b := make([]byte, ed25519.SeedSize)
	b[0] = seed
	priv := ed25519.NewKeyFromSeed(b)
	return ReleaseKey{name, priv.Public().(ed25519.PublicKey)}, priv
}

func testRelease() Release {
	h := strings.Repeat("a", 64)
	file := func(p string, mode uint32) FileArtifact {
		return FileArtifact{Path: p, SHA256: h, Size: 10, Mode: mode, GzURL: "/downloads/files/" + h + ".gz", GzSHA256: h, GzSize: 5}
	}
	return Release{Product: Product, Version: "0.7.1", Build: 710, PublishedAt: "2026-12-24T00:00:00Z",
		MacOS: &BundleRelease{Files: []FileArtifact{file("Contents/MacOS/OliverACCTS", 0o755), file("Contents/Helpers/accts-agent", 0o755),
			file("Contents/Info.plist", 0o644), file("Contents/_CodeSignature/CodeResources", 0o644)}},
		Windows: map[string]*BundleRelease{"amd64": {Files: []FileArtifact{file(WindowsProgram, 0o755)}}}}
}

func TestSignedRelease(t *testing.T) {
	main, mainPriv := testKey("main", 1)
	backup, backupPriv := testKey("backup", 2)
	_, other := testKey("other", 3)
	keys := []ReleaseKey{main, backup}
	payload, _ := json.Marshal(testRelease())
	for name, priv := range map[string]ed25519.PrivateKey{"main": mainPriv, "backup": backupPriv} {
		raw, err := SignRelease(payload, priv)
		if err != nil {
			t.Fatal(err)
		}
		r, err := OpenRelease(raw, keys)
		if err != nil || r.Build != 710 || r.Files("darwin", "arm64") == nil || r.Files("linux", "amd64") != nil {
			t.Fatalf("%s: %+v %v", name, r, err)
		}
		if r.Files("windows", "arm64") != r.Windows["amd64"] {
			t.Fatal("ARM64 can run the x64 program")
		}
		if _, err := OpenRelease(raw, nil); !errors.Is(err, ErrUntrustedRelease) {
			t.Fatalf("a program without keys accepted a release: %v", err)
		}
		// Every single byte counts, whether it is in the content or the signature.
		var s signedRelease
		_ = json.Unmarshal(raw, &s)
		for i := range s.Payload {
			s.Payload[i] ^= 1
			changed, _ := json.Marshal(s)
			if _, err := OpenRelease(changed, keys); !errors.Is(err, ErrUntrustedRelease) {
				t.Fatalf("changed byte %d: %v", i, err)
			}
			s.Payload[i] ^= 1
		}
		for i := range s.Signatures[0].Signature {
			s.Signatures[0].Signature[i] ^= 1
			changed, _ := json.Marshal(s)
			if _, err := OpenRelease(changed, keys); !errors.Is(err, ErrUntrustedRelease) {
				t.Fatalf("changed signature byte %d: %v", i, err)
			}
			s.Signatures[0].Signature[i] ^= 1
		}
	}
	raw, _ := SignRelease(payload, other)
	if _, err := OpenRelease(raw, keys); !errors.Is(err, ErrUntrustedRelease) {
		t.Fatal(err)
	}
	// A signature for something else must not count for a release.
	var s signedRelease
	_ = json.Unmarshal(raw, &s)
	s.Signatures = []releaseSignature{{main.ID(), ed25519.Sign(mainPriv, payload)}}
	plain, _ := json.Marshal(s)
	if _, err := OpenRelease(plain, keys); !errors.Is(err, ErrUntrustedRelease) {
		t.Fatal(err)
	}
	for _, junk := range []string{"", "{}", "null", "[]", `{"format":"` + releaseFormat + `"}`, strings.Repeat("x", MaxReleaseBytes+1)} {
		if _, err := OpenRelease([]byte(junk), keys); err == nil {
			t.Fatalf("accepted %.40q", junk)
		}
	}
}

func TestReleaseValidate(t *testing.T) {
	good := testRelease()
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Release){
		"product":       func(r *Release) { r.Product = "x" },
		"version":       func(r *Release) { r.Version = "1" },
		"build":         func(r *Release) { r.Build = 0 },
		"min build":     func(r *Release) { r.MinBuild = 711 },
		"time":          func(r *Release) { r.PublishedAt = "" },
		"nothing":       func(r *Release) { r.MacOS, r.Windows = nil, nil },
		"arch":          func(r *Release) { r.Windows["386"] = r.Windows["amd64"] },
		"traversal":     func(r *Release) { r.MacOS.Files[0].Path = "../x" },
		"windows path":  func(r *Release) { r.Windows["amd64"].Files[0].Path = "other.exe" },
		"foreign url":   func(r *Release) { r.MacOS.Files[0].GzURL = "https://example.com/x.gz" },
		"no helper":     func(r *Release) { r.MacOS.Files = append(r.MacOS.Files[:1], r.MacOS.Files[2:]...) },
		"no signature":  func(r *Release) { r.MacOS.Files = r.MacOS.Files[:3] },
		"too large":     func(r *Release) { r.MacOS.Files[0].Size = MaxDeltaTarget + 1 },
		"no mode":       func(r *Release) { r.MacOS.Files[0].Mode = 0o644 },
		"foreign delta": func(r *Release) { r.MacOS.Deltas = []DeltaArtifact{{Path: "Contents/Info.plist"}} },
	} {
		r := testRelease()
		change(&r)
		if r.Validate() == nil {
			t.Errorf("accepted: %s", name)
		}
	}
}

func TestReleaseKeys(t *testing.T) {
	main, _ := testKey("main", 1)
	backup, _ := testKey("backup", 2)
	both, err := ParseReleaseKeys("# comment\n\n" + main.String() + "\n" + backup.String() + "\n")
	if checkKeys(both, err) != nil || len(both) != 2 || both[1].ID() != backup.ID() {
		t.Fatal(both, err)
	}
	one, err := ParseReleaseKeys(main.String())
	if !errors.Is(checkKeys(one, err), ErrNoReleaseKeys) {
		t.Fatal("one key is not enough for a build")
	}
	if checkKeys(ParseReleaseKeys("")) == nil {
		t.Fatal("no keys are not enough for a build")
	}
	for _, bad := range []string{"main", "main x", "main " + base64.StdEncoding.EncodeToString(make([]byte, 32)), main.String() + "\nbackup " + strings.Fields(main.String())[1], main.String() + "\n" + main.String()} {
		if _, err := ParseReleaseKeys(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// Whatever is in the source must at least be readable, and never a test key.
	if builtinErr != nil {
		t.Fatal(builtinErr)
	}
	for _, k := range BuiltinKeys() {
		for seed := range 256 {
			if test, _ := testKey("", byte(seed)); k.ID() == test.ID() {
				t.Fatal("a test key is built in")
			}
		}
	}
}
