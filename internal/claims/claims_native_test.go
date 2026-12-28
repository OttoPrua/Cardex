package claims

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestConflictsNativePaths(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "pkg/run.go", "package pkg\n")
	rel, err := filepath.Rel(root, filepath.Join(root, "pkg", "run.go"))
	if err != nil {
		t.Fatal(err)
	}

	windows := runtime.GOOS == "windows"
	for _, tc := range []struct {
		name, left, right, path string
		conflict                bool
	}{
		{"separators", `internal\host\run.go`, "internal/host/run.go", "internal/host/run.go", windows},
		{"file prefix", `a\b\c.go`, "a/b", "", false},
		{"new in directory", `a\b\c.go`, "a/b/", "a/b/c.go", windows},
		{"case", "Foo.go", "foo.go", "Foo.go", windows || runtime.GOOS == "darwin"},
		{"relative", filepath.FromSlash("pkg/../") + rel, "pkg/run.go", "pkg/run.go", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Conflicts([]model.Card{
				{ID: "A", Kind: model.KindDev, Claims: []model.Claim{{Path: tc.left}}},
				{ID: "B", Kind: model.KindDev, Claims: []model.Claim{{Path: tc.right}}},
			}, func(path string) bool { return path == "pkg/run.go" })
			if err != nil {
				t.Fatal(err)
			}
			if !tc.conflict && len(got) != 0 || tc.conflict && (len(got) != 1 || got[0].Path != tc.path) {
				t.Fatalf("%s: conflicts for %q and %q = %#v, want conflict=%t path=%q", runtime.GOOS, tc.left, tc.right, got, tc.conflict, tc.path)
			}
		})
	}
}
