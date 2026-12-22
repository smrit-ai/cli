package version

import "testing"

// A `go install ...@v0.2.1` build carries no ldflags. The module version Go
// records is the only thing that says which release it is.
func TestReleaseVersionOfAGoInstall(t *testing.T) {
	for _, c := range []struct{ stamped, module, want string }{
		{devVersion, "v0.2.1", "0.2.1"},
		{devVersion, "v1.10.0", "1.10.0"},
		// Built from a checkout, or from a commit between releases: a
		// development build, which `smrit upgrade` leaves alone.
		{devVersion, "(devel)", devVersion},
		{devVersion, "", devVersion},
		{devVersion, "v0.2.1-0.20261223000000-abcdefabcdef", devVersion},
		{devVersion, "v0.2.1+dirty", devVersion},
		// A release build's own stamp wins.
		{"0.3.0", "v0.2.1", "0.3.0"},
	} {
		if got := resolve(c.stamped, c.module); got != c.want {
			t.Errorf("resolve(%q, %q) = %q, want %q", c.stamped, c.module, got, c.want)
		}
	}
}
