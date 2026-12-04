package state

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"paragit/internal/eol"
	"paragit/internal/fsops"
	"paragit/internal/model"
)

func TestVersionOnlyMatchesFullRead(t *testing.T) {
	directory := t.TempDir()
	root, err := fsops.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, size := range []int{0, 1<<20 - 1, 1 << 20, 1<<20 + 1} {
		body := bytes.Repeat([]byte("A\r\n"), (size+2)/3)[:size]
		if err := os.WriteFile(filepath.Join(directory, "f"), body, 0755); err != nil {
			t.Fatal(err)
		}
		for _, policy := range []string{eol.Raw, eol.LF, eol.CRLF, eol.AutoCRLF, eol.AutoLF} {
			hint := model.FileVersion{Kind: model.Regular, Mode: 0644, Eol: policy}
			want, _, err := ReadVersion(root, "f", hint, true)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadVersionOnly(root, "f", hint, true)
			if err != nil || got != want {
				t.Fatalf("policy %q size %d: got %+v, %v, want %+v", policy, size, got, err, want)
			}
		}
	}
}

func BenchmarkRawVersionOnly(b *testing.B) {
	directory := b.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "payload"), bytes.Repeat([]byte("raw marker\n"), 1<<21), 0600); err != nil {
		b.Fatal(err)
	}
	root, err := fsops.OpenRoot(directory)
	if err != nil {
		b.Fatal(err)
	}
	defer root.Close()
	for _, strategy := range []struct {
		name string
		read func() (model.FileVersion, error)
	}{
		{"buffered", func() (model.FileVersion, error) {
			version, _, err := ReadVersion(root, "payload", model.FileVersion{}, true)
			return version, err
		}},
		{"streamed", func() (model.FileVersion, error) {
			return ReadVersionOnly(root, "payload", model.FileVersion{}, true)
		}},
	} {
		b.Run(strategy.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := strategy.read(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
