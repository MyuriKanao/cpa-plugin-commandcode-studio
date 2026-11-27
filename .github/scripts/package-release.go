// Command package-release zips a built plugin library the way CPA's plugin
// store installs it: one library at the archive root. It prints the
// archive's checksum line ("<sha256>  <archive>") for checksums.txt.
//
//	go run ./.github/scripts/package-release.go -library dist/commandcode-studio.so -archive dist/commandcode-studio_0.3.0_linux_amd64.zip
package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() {
	library := flag.String("library", "", "built plugin library")
	archive := flag.String("archive", "", "zip to write")
	flag.Parse()
	if *library == "" || *archive == "" {
		fail("-library and -archive are required")
	}
	if err := pack(*library, *archive); err != nil {
		fail(err.Error())
	}
	data, err := os.ReadFile(*archive)
	if err != nil {
		fail(err.Error())
	}
	sum := sha256.Sum256(data)
	fmt.Printf("%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(*archive))
}

func pack(library, archive string) error {
	in, err := os.Open(library)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(archive)
	if err != nil {
		return err
	}
	w := zip.NewWriter(out)
	h := &zip.FileHeader{Name: filepath.Base(library), Method: zip.Deflate}
	// A fixed time keeps the archive, and so its checksum, reproducible.
	h.Modified = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.SetMode(0o755)
	entry, err := w.CreateHeader(h)
	if err == nil {
		_, err = io.Copy(entry, in)
	}
	if err == nil {
		err = w.Close()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "package-release:", msg)
	os.Exit(1)
}
