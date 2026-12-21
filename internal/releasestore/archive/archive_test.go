package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func thin(cpu uint32, platform uint32) []byte {
	b := make([]byte, 56)
	order := binary.LittleEndian
	order.PutUint32(b, mach64)
	order.PutUint32(b[4:], cpu)
	order.PutUint32(b[12:], mhExecute)
	order.PutUint32(b[16:], 1)
	order.PutUint32(b[20:], 24)
	order.PutUint32(b[32:], 0x32)
	order.PutUint32(b[36:], 24)
	order.PutUint32(b[40:], platform)
	return b
}

func universal(is64 bool) []byte {
	b := make([]byte, 8192+56)
	headerSize := 20
	magic := uint32(fat32)
	if is64 {
		headerSize = 32
		magic = fat64
	}
	order := binary.BigEndian
	order.PutUint32(b, magic)
	order.PutUint32(b[4:], 2)
	for i, cpu := range []uint32{0x01000007, cpuARM64} {
		offset := (i + 1) * 4096
		h := b[8+i*headerSize:]
		order.PutUint32(h, cpu)
		if is64 {
			order.PutUint64(h[8:], uint64(offset))
			order.PutUint64(h[16:], 56)
			order.PutUint32(h[24:], 12)
		} else {
			order.PutUint32(h[8:], uint32(offset))
			order.PutUint32(h[12:], 56)
			order.PutUint32(h[16:], 12)
		}
		copy(b[offset:], thin(cpu, 1))
	}
	return b
}

type member struct {
	name string
	data []byte
	mode os.FileMode
	kind byte
	link string
}

func tarAsset(t *testing.T, members ...member) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for _, m := range members {
		kind := m.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		h := &tar.Header{Name: m.name, Typeflag: kind, Size: int64(len(m.data)), Mode: int64(m.mode.Perm()), Linkname: m.link}
		if m.mode&os.ModeSetuid != 0 {
			h.Mode |= 04000
		}
		if m.mode&os.ModeSetgid != 0 {
			h.Mode |= 02000
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func zipAsset(t *testing.T, members ...member) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, m := range members {
		h := &zip.FileHeader{Name: m.name, Method: zip.Deflate}
		h.SetMode(m.mode)
		dst, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dst.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func fixture(t *testing.T, data []byte) (string, string) {
	t.Helper()
	work := t.TempDir()
	asset := filepath.Join(work, "asset")
	if err := os.WriteFile(asset, data, 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(work, "staging")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	return asset, dest
}

func TestMaterializeFormats(t *testing.T) {
	bin := thin(cpuARM64, 1)
	for _, tt := range []struct {
		name, export string
		data         []byte
	}{
		{"tool", "tool", bin},
		{"tool.tar.gz", "bundle/tool", tarAsset(t, member{name: "./", kind: tar.TypeDir}, member{name: "./bundle/tool", data: bin}, member{name: "./bundle/", kind: tar.TypeDir}, member{name: "bundle/data.txt", data: []byte("data")})},
		{"tool.zip", "bundle/tool", zipAsset(t, member{name: "bundle/tool", data: bin}, member{name: "bundle/data.txt", data: []byte("data")})},
		{"fat", "fat", universal(false)},
		{"fat64", "fat64", universal(true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asset, dest := fixture(t, tt.data)
			// Regardless of publisher's file permissions, a declared binary
			// becomes owner-executable only after structural verification.
			bins := map[string]string{"tool": tt.export}
			if err := Materialize(asset, tt.name, dest, bins); err != nil {
				t.Fatal(err)
			}
			if err := VerifyExports(dest, bins); err != nil {
				t.Fatal(err)
			}
			got, err := os.Stat(filepath.Join(dest, tt.export))
			if err != nil || got.Mode().Perm() != 0700 {
				t.Fatalf("export mode=%v error=%v", got, err)
			}
		})
	}
}

func TestMaliciousArchiveMembers(t *testing.T) {
	bin := member{name: "tool", data: thin(cpuARM64, 1)}
	for _, tt := range []struct {
		name string
		bad  member
		zip  bool
	}{
		{"traversal", member{name: "../escaped", data: []byte("bad")}, true},
		{"absolute", member{name: "/escaped", data: []byte("bad")}, true},
		{"backslash", member{name: "a\\b", data: []byte("bad")}, true},
		{"colon", member{name: "C:/path", data: []byte("bad")}, true},
		{"control", member{name: "bad\nname", data: []byte("bad")}, true},
		{"interior dot", member{name: "a/./b", data: []byte("bad")}, true},
		{"duplicate", bin, true},
		{"case alias", member{name: "TOOL", data: bin.data}, true},
		{"file as parent", member{name: "tool/extra", data: []byte("bad")}, true},
		{"symlink", member{name: "link", kind: tar.TypeSymlink, link: "../escaped", mode: os.ModeSymlink, data: nil}, true},
		{"hardlink", member{name: "link", kind: tar.TypeLink, link: "tool"}, false},
		{"fifo", member{name: "fifo", kind: tar.TypeFifo}, false},
		{"setuid", member{name: "privileged", data: bin.data, mode: os.ModeSetuid | 0755}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.zip {
				asset, dest := fixture(t, zipAsset(t, bin, tt.bad))
				if err := Materialize(asset, "archive.zip", dest, map[string]string{"tool": "tool"}); err == nil {
					t.Fatal("malicious zip accepted")
				}
			}
			asset, dest := fixture(t, tarAsset(t, bin, tt.bad))
			if err := Materialize(asset, "archive.tar.gz", dest, map[string]string{"tool": "tool"}); err == nil {
				t.Fatal("malicious tar accepted")
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "escaped")); !os.IsNotExist(err) {
				t.Fatalf("escaped staging directory: %v", err)
			}
		})
	}
}

func TestArchiveDirectoryAlias(t *testing.T) {
	asset, dest := fixture(t, zipAsset(t,
		member{name: "Pkg/tool", data: thin(cpuARM64, 1)},
		member{name: "pkg/data", data: []byte("other")},
	))
	if err := Materialize(asset, "archive.zip", dest, map[string]string{"tool": "Pkg/tool"}); err == nil {
		t.Fatal("case-ambiguous parent names accepted")
	}
}

func TestUnicodeNormalizationAliasOnHostVolume(t *testing.T) {
	// The check includes filesystem identity, so normalization aliases are
	// rejected where the host volume treats them as the same name.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "caf\u00e9"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cafe\u0301")); os.IsNotExist(err) {
		t.Skip("host filesystem does not alias the two spellings")
	} else if err != nil {
		t.Fatal(err)
	}
	asset, dest := fixture(t, zipAsset(t,
		member{name: "caf\u00e9/tool", data: thin(cpuARM64, 1)},
		member{name: "cafe\u0301/data", data: []byte("other")},
	))
	if err := Materialize(asset, "archive.zip", dest, map[string]string{"tool": "caf\u00e9/tool"}); err == nil {
		t.Fatal("normalization-ambiguous parent names accepted")
	}
}

func TestExtractionResourceLimits(t *testing.T) {
	bin := member{name: "tool", data: thin(cpuARM64, 1)}
	extra := member{name: "data", data: bytes.Repeat([]byte("z"), 256)}
	bins := map[string]string{"tool": "tool"}
	for _, tt := range []struct {
		name   string
		data   []byte
		limits limits
	}{
		{"archive.zip", zipAsset(t, bin, extra), limits{4096, 128, 4096, 16}},
		{"archive.tar.gz", tarAsset(t, bin, extra), limits{4096, 4096, 128, 16}},
		{"archive.zip", zipAsset(t, bin, extra), limits{4096, 4096, 4096, 1}},
		{"archive.tar.gz", tarAsset(t, bin, extra), limits{16, 4096, 4096, 16}},
	} {
		asset, dest := fixture(t, tt.data)
		if err := materialize(asset, tt.name, dest, bins, tt.limits); err == nil {
			t.Fatalf("oversized archive accepted (%+v)", tt.limits)
		}
	}
}

func TestMalformedArchives(t *testing.T) {
	bin := member{name: "tool", data: thin(cpuARM64, 1)}
	zipBytes := zipAsset(t, bin)
	tarBytes := tarAsset(t, bin)
	forgedCount := bytes.Clone(zipBytes)
	// Falsify both counts in the end of central directory record.
	binary.LittleEndian.PutUint16(forgedCount[len(forgedCount)-14:], 0)
	binary.LittleEndian.PutUint16(forgedCount[len(forgedCount)-12:], 0)
	zip64Size := bytes.Clone(zipBytes)
	binary.LittleEndian.PutUint32(zip64Size[len(zip64Size)-10:], 0xffffffff)
	zip64Offset := bytes.Clone(zipBytes)
	binary.LittleEndian.PutUint32(zip64Offset[len(zip64Offset)-6:], 0xffffffff)
	badChecksum := bytes.Clone(tarBytes)
	badChecksum[len(badChecksum)-8] ^= 1
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"archive.zip", zipBytes[:len(zipBytes)-10]},
		{"archive.zip", forgedCount},
		{"archive.zip", zip64Size},
		{"archive.zip", zip64Offset},
		{"archive.tar.gz", tarBytes[:len(tarBytes)-2]},
		{"archive.tar.gz", badChecksum},
		{"archive.tar.gz", append(bytes.Clone(tarBytes), tarBytes...)},
	} {
		asset, dest := fixture(t, tt.data)
		if err := Materialize(asset, tt.name, dest, map[string]string{"tool": "tool"}); err == nil {
			t.Fatal("malformed archive accepted")
		}
	}
}

func TestMachORejection(t *testing.T) {
	badFat := universal(false)
	// Claim the x86 image is arm64 in the architecture header.
	binary.BigEndian.PutUint32(badFat[8:], cpuARM64)
	malformedCommand := thin(cpuARM64, 1)
	binary.LittleEndian.PutUint32(malformedCommand[36:], 128)
	for _, data := range [][]byte{
		thin(0x01000007, 1),
		thin(cpuARM64, 2),
		[]byte("#!/bin/sh\nexit 0\n"),
		badFat,
		malformedCommand,
	} {
		asset, dest := fixture(t, data)
		if err := Materialize(asset, "tool", dest, map[string]string{"tool": "tool"}); err == nil {
			t.Fatal("invalid Mach-O accepted")
		}
	}
}

func TestVerifyExportsTampering(t *testing.T) {
	bins := map[string]string{"tool": "tool"}
	asset, dest := fixture(t, thin(cpuARM64, 1))
	if err := Materialize(asset, "tool", dest, bins); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dest, "tool")
	if err := os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyExports(dest, bins); err == nil {
		t.Fatal("nonexecutable export accepted")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(asset, target); err != nil {
		t.Fatal(err)
	}
	if err := VerifyExports(dest, bins); err == nil {
		t.Fatal("symlink export accepted")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(asset, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyExports(dest, bins); err == nil {
		t.Fatal("hardlinked export accepted")
	}
}

func TestExactExportNames(t *testing.T) {
	asset, dest := fixture(t, zipAsset(t, member{name: "Package/Tool", data: thin(cpuARM64, 1)}))
	if err := Materialize(asset, "archive.zip", dest, map[string]string{"tool": "package/tool"}); err == nil {
		t.Fatal("nonexact archive export accepted")
	}
	asset, dest = fixture(t, zipAsset(t, member{name: "Package/Tool", data: thin(cpuARM64, 1)}))
	if err := Materialize(asset, "archive.zip", dest, map[string]string{"tool": "Package/Tool"}); err != nil {
		t.Fatal(err)
	}
	if err := VerifyExports(dest, map[string]string{"tool": "Package/tool"}); err == nil {
		t.Fatal("nonexact installed file export accepted")
	}
	if err := VerifyExports(dest, map[string]string{"tool": "package/Tool"}); err == nil {
		t.Fatal("nonexact installed directory export accepted")
	}
}

func TestStagingMustBeEmptyAndPhysical(t *testing.T) {
	asset, dest := fixture(t, thin(cpuARM64, 1))
	unrelated := filepath.Join(dest, "unrelated")
	if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Materialize(asset, "tool", dest, map[string]string{"tool": "tool"}); err == nil {
		t.Fatal("nonempty destination accepted")
	}
	if got, err := os.ReadFile(unrelated); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated file changed: %q %v", got, err)
	}
	link := filepath.Join(filepath.Dir(dest), "link")
	if err := os.Symlink(dest, link); err != nil {
		t.Fatal(err)
	}
	if err := Materialize(asset, "tool", link, map[string]string{"tool": "tool"}); err == nil {
		t.Fatal("symlink destination accepted")
	}
}
