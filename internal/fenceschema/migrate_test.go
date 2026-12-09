package fenceschema

import (
	"testing"
	"testing/fstest"
)

func TestVersion(t *testing.T) {
	if v := Version(); v < 5 {
		t.Fatalf("Version() = %d", v)
	}
}

func TestLatestVersion(t *testing.T) {
	file := &fstest.MapFile{Data: []byte("-- +goose Up\n")}
	tests := []struct {
		name  string
		files []string
		want  int64
		ok    bool
	}{
		{"ordered", []string{"0001_a.sql", "0002_b.sql", "0010_c.sql"}, 10, true},
		{"unordered", []string{"0003_a.sql", "0001_b.sql"}, 3, true},
		{"no prefix", []string{"init.sql"}, 0, false},
		{"bad prefix", []string{"x1_init.sql"}, 0, false},
		{"zero", []string{"0000_init.sql"}, 0, false},
		{"empty", nil, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{"README.md": file}
			for _, f := range tt.files {
				fsys[f] = file
			}
			got, err := latestVersion(fsys)
			if (err == nil) != tt.ok || got != tt.want {
				t.Fatalf("latestVersion = %d, %v", got, err)
			}
		})
	}
}
