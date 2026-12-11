package service

import "testing"

func TestLocalFolderRootsOverlap(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{"same path", `E:\work\docs`, `E:\work\docs`, true},
		{"same path trailing slash", `E:\work\docs`, `E:\work\docs\`, true},
		{"child of bind root", `E:\work\docs\sub`, `E:\work\docs`, true},
		{"parent of bind root", `E:\work`, `E:\work\docs`, true},
		{"sibling not overlap", `E:\work\docs-a`, `E:\work\docs-b`, false},
		{"prefix but different segment", `E:\work\doc`, `E:\work\docs`, false},
		{"unrelated", `D:\data`, `E:\work\docs`, false},
		{"empty one side", ``, `E:\work\docs`, false},
		{"relative path not prefixed match", `work\docs`, `E:\work\docs`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := localFolderRootsOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("overlap(%q,%q)=%v want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
