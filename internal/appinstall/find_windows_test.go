package appinstall

import "testing"

// Uses packages that every Windows has, or cannot have.
func TestPackagesOf(t *testing.T) {
	names, ok := packagesOf("Microsoft.AAD.BrokerPlugin_cw5n1h2txyewy")
	t.Log(names, ok)
	if !ok {
		t.Fatal("cannot ask for packages")
	}
	for _, full := range names {
		if packageVersion(full) == "" || !packageThere(full) {
			t.Error("cannot read", full)
		}
	}
	if names, ok := packagesOf("Oliver.NotThere_2p2nqsd0c76g0"); !ok || len(names) != 0 {
		t.Fatal(names, ok)
	}
	if packageThere("Oliver.NotThere_1.0.0.0_x64__2p2nqsd0c76g0") {
		t.Fatal("found a package that does not exist")
	}
}
