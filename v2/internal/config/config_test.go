package config

import "testing"

func TestAuthAndRoots(t *testing.T) {
	m := map[string]string{"SQUEEZARR_RUNNER_TOKEN": "worker"}
	env := func(k string) string { return m[k] }
	if _, err := read(env); err == nil {
		t.Fatal("implicit passwordless")
	}
	m["SQUEEZARR_PASSWORDLESS"] = "true"
	c, err := read(env)
	if err != nil || !c.Passwordless || c.Roots[0].VirtualPath != "/data" {
		t.Fatalf("passwordless: %v", err)
	}
	m["SQUEEZARR_PASSWORD"] = "admin"
	c, err = read(env)
	if err != nil || c.Passwordless {
		t.Fatal("nonempty password must win")
	}
	m["SQUEEZARR_PASSWORD"] = "worker"
	if _, err := read(env); err == nil {
		t.Fatal("shared credential")
	}
	for _, roots := range [][]Root{
		{{ID: "a", Path: "/config/media"}},
		{{ID: "a", Path: "/library"}, {ID: "b", Path: "/library/movies"}},
		{{ID: "a", Path: "/data/a", Marker: "same"}, {ID: "b", Path: "/data/b", Marker: "same"}},
		{{ID: "../x", Path: "/data"}},
	} {
		if ValidateRoots(roots, "/config") == nil {
			t.Error("unsafe roots accepted")
		}
	}
}
