package pathglob

import "testing"

func TestValidate(t *testing.T) {
	t.Parallel()
	ok := []string{
		".github/workflows/**",
		"*.yml",
		"deploy/**/*.yaml",
		"auth/policy.json",
		"**/secrets.txt",
		"a/**/b",
	}
	for _, pattern := range ok {
		if err := Validate(pattern); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", pattern, err)
		}
	}
	bad := []string{
		"",
		"   ",
		"/etc/passwd",
		"../secret",
		"foo/../../etc",
		`deploy\manifest.yml`,
		"foo/**bar",
		"foo[bar",
		"C:/windows",
		"foo//bar",
	}
	for _, pattern := range bad {
		if err := Validate(pattern); err == nil {
			t.Errorf("Validate(%q) = nil, want an error", pattern)
		}
	}
}

func TestMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{".github/workflows/**", ".github/workflows/ci.yml", true},
		{".github/workflows/**", ".github/workflows", true},
		{".github/workflows/**", ".github/workflows/nested/x", true},
		{".github/workflows/*", ".github/workflows/ci.yml", true},
		{".github/workflows/*", ".github/workflows/nested/x", false},
		{"*.yml", "ci.yml", true},
		{"*.yml", "deploy/ci.yml", false},
		{"**/*.yml", "deploy/ci.yml", true},
		{"auth/policy.json", "auth/policy.json", true},
		{"auth/policy.json", "auth/policy.json.bak", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"deploy/[ab].yml", "deploy/a.yml", true},
		{"deploy/[ab].yml", "deploy/c.yml", false},
		{"README.md", "readme.md", false},
		{".github/**", "src/main.go", false},
		{"../secret", "secret", false},
	}
	for _, tc := range cases {
		got := Match(tc.pattern, tc.path)
		if got != tc.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestCoversPrefix(t *testing.T) {
	t.Parallel()
	if !CoversPrefix("vendor/**", "vendor/lib") {
		t.Fatal("vendor/** should cover submodule vendor/lib")
	}
	if !CoversPrefix("vendor/lib/secret.txt", "vendor/lib") {
		t.Fatal("a file pattern inside a submodule should cover that submodule")
	}
	if CoversPrefix("README.md", "vendor/lib") {
		t.Fatal("README.md does not cover vendor/lib")
	}
	if !CoversPrefix("**/*.yml", "vendor/lib") {
		t.Fatal("**/*.yml covers every submodule")
	}
	if CoversPrefix("other/**", "vendor/lib") {
		t.Fatal("other/** does not cover vendor/lib")
	}
}
