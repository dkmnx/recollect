package upgrade

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxExtracted bounds the decompressed bytes read from an archive so a small
// compressed entry cannot consume unbounded CPU or memory.
const maxExtracted = 256 << 20

func extractBinary(archivePath, binaryName, dest string) error {
	switch {
	case strings.HasSuffix(archivePath, ".zip"):
		return extractZip(archivePath, binaryName, dest, maxExtracted)
	case strings.HasSuffix(archivePath, ".tar.gz"):
		return extractTarGz(archivePath, binaryName, dest, maxExtracted)
	default:
		return fmt.Errorf("unsupported archive %s", filepath.Base(archivePath))
	}
}

func extractTarGz(archivePath, binaryName, dest string, limit int64) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(archivePath), err)
	}
	defer compressed.Close()

	budget := &extractBudget{max: limit}
	reader := tar.NewReader(budget.wrap(compressed))
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.Base(archivePath), err)
		}
		if normalizeEntryName(header.Name) != binaryName {
			continue
		}
		if found {
			return fmt.Errorf("%s contains more than one %s", filepath.Base(archivePath), binaryName)
		}
		found = true
		if header.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s entry %s is not a regular file (type %q)", filepath.Base(archivePath), binaryName, header.Typeflag)
		}
		if err := writeEntry(dest, reader); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("%s does not contain %s", filepath.Base(archivePath), binaryName)
	}
	return nil
}

func extractZip(archivePath, binaryName, dest string, limit int64) error {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(archivePath), err)
	}
	defer archive.Close()

	budget := &extractBudget{max: limit}
	found := false
	for _, entry := range archive.File {
		if normalizeEntryName(entry.Name) != binaryName {
			continue
		}
		if found {
			return fmt.Errorf("%s contains more than one %s", filepath.Base(archivePath), binaryName)
		}
		found = true
		if !entry.FileInfo().Mode().IsRegular() {
			return fmt.Errorf("%s entry %s is not a regular file", filepath.Base(archivePath), binaryName)
		}
		reader, err := entry.Open()
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.Base(archivePath), err)
		}
		writeErr := writeEntry(dest, budget.wrap(reader))
		closeErr := reader.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return fmt.Errorf("read %s: %w", filepath.Base(archivePath), closeErr)
		}
	}
	if !found {
		return fmt.Errorf("%s does not contain %s", filepath.Base(archivePath), binaryName)
	}
	return nil
}

func normalizeEntryName(name string) string {
	return strings.TrimPrefix(name, "./")
}

func writeEntry(dest string, reader io.Reader) error {
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, reader); err != nil {
		_ = file.Close()
		_ = os.Remove(dest)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}

type extractBudget struct {
	total int64
	max   int64
}

func (b *extractBudget) wrap(reader io.Reader) io.Reader {
	return &budgetReader{reader: reader, budget: b}
}

type budgetReader struct {
	reader io.Reader
	budget *extractBudget
}

func (r *budgetReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.budget.total += int64(n)
	if r.budget.total > r.budget.max {
		return n, fmt.Errorf("archive expands beyond %d bytes", r.budget.max)
	}
	return n, err
}
