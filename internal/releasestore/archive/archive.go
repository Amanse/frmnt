// Package archive materializes a verified release asset into a private directory.
// It does not publish installations, execute binaries, or remove files.
package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	maxArchiveBytes = 512 << 20
	maxPayloadBytes = 1 << 30
	maxMemberBytes  = 512 << 20
	maxEntries      = 20000
	maxPathBytes    = 4096
	maxPathDepth    = 64
)

type limits struct {
	archive, payload, member int64
	entries                  int
}

var defaultLimits = limits{maxArchiveBytes, maxPayloadBytes, maxMemberBytes, maxEntries}

// Materialize extracts assetPath according to the release asset's exact filename.
// dest must be an existing, empty, private directory. If extraction fails, the
// caller may discard its own staging directory; no files are removed here.
func Materialize(assetPath, assetName, dest string, bins map[string]string) error {
	return materialize(assetPath, assetName, dest, bins, defaultLimits)
}

func materialize(assetPath, assetName, dest string, bins map[string]string, bounds limits) error {
	assetInfo, err := os.Lstat(assetPath)
	if err != nil {
		return err
	}
	if !assetInfo.Mode().IsRegular() || assetInfo.Size() <= 0 || assetInfo.Size() > bounds.archive {
		return fmt.Errorf("release asset must be a bounded regular file")
	}
	asset, err := os.Open(assetPath)
	if err != nil {
		return err
	}
	defer asset.Close()
	openedInfo, err := asset.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(assetInfo, openedInfo) || openedInfo.Size() != assetInfo.Size() {
		return fmt.Errorf("asset changed while opening")
	}
	return materializeFile(asset, assetName, dest, bins, bounds, false)
}

// MaterializeFile keeps extraction on the same open file descriptor the
// caller has verified. The caller retains ownership of the descriptor.
func MaterializeFile(asset *os.File, assetName, dest string, bins map[string]string) error {
	return materializeFile(asset, assetName, dest, bins, defaultLimits, false)
}

func materializeFile(asset *os.File, assetName, dest string, bins map[string]string, bounds limits, inspection bool) error {
	if asset == nil {
		return fmt.Errorf("asset file is required")
	}
	if err := validPath(assetName); err != nil || strings.Contains(assetName, "/") {
		return fmt.Errorf("invalid release asset filename %q", assetName)
	}
	if !inspection {
		if err := validateExports(bins); err != nil {
			return err
		}
	}
	assetInfo, err := asset.Stat()
	if err != nil {
		return err
	}
	if !assetInfo.Mode().IsRegular() || assetInfo.Size() <= 0 || assetInfo.Size() > bounds.archive {
		return fmt.Errorf("release asset must be a bounded regular file")
	}

	root, err := openPhysicalRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()

	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	_, readErr := directory.ReadDir(1)
	closeErr := directory.Close()
	if readErr != io.EOF {
		if readErr != nil {
			return readErr
		}
		return fmt.Errorf("staging directory must be empty")
	}
	if closeErr != nil {
		return closeErr
	}

	x := extractor{root: root, bounds: bounds, nodes: make(map[string]node), aliases: make(map[string]string)}
	// Limit actual reads to the observed asset size even if a writer changes
	// the input file during extraction.
	switch lower := strings.ToLower(assetName); {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		err = x.tarGzip(io.NewSectionReader(asset, 0, assetInfo.Size()))
	case strings.HasSuffix(lower, ".zip"):
		err = x.zip(asset, assetInfo.Size())
	case strings.HasSuffix(lower, ".pkg"), strings.HasSuffix(lower, ".dmg"), strings.HasSuffix(lower, ".tar"):
		err = fmt.Errorf("unsupported release asset format %q", assetName)
	default:
		err = x.file(assetName, 0600, assetInfo.Size(), io.NewSectionReader(asset, 0, assetInfo.Size()))
	}
	if err != nil {
		return err
	}
	finalInfo, err := asset.Stat()
	if err != nil {
		return err
	}
	if finalInfo.Size() != assetInfo.Size() || !finalInfo.ModTime().Equal(assetInfo.ModTime()) {
		return fmt.Errorf("asset changed during extraction")
	}
	for command, name := range bins {
		if entry, ok := x.nodes[name]; !ok || entry.directory {
			return fmt.Errorf("export %q has no exact archive member %q", command, name)
		}
	}
	if inspection {
		return nil
	}
	return verifyExports(root, bins, true)
}

// VerifyExports checks declared exports without changing permissions or content.
func VerifyExports(root string, bins map[string]string) error {
	if err := validateExports(bins); err != nil {
		return err
	}
	opened, err := openPhysicalRoot(root)
	if err != nil {
		return err
	}
	defer opened.Close()
	return verifyExports(opened, bins, false)
}

func openPhysicalRoot(dir string) (*os.Root, error) {
	before, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	owner, ok := before.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 || before.Mode().Perm()&0022 != 0 {
		return nil, fmt.Errorf("unsafe extraction root %q", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, fmt.Errorf("extraction root changed while opening")
	}
	return root, nil
}

// Paths use slash-separated archive syntax. No path cleaning or platform path
// reinterpretation is performed. One conventional leading './' is handled by
// archivePath, for archive members only.
func validPath(name string) error {
	if !utf8.ValidString(name) || name == "" || len(name) > maxPathBytes || strings.ContainsAny(name, "\\:") {
		return fmt.Errorf("unsafe archive path %q", name)
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxPathDepth {
		return fmt.Errorf("archive path too deep: %q", name)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return fmt.Errorf("unsafe archive path %q", name)
		}
		for _, r := range part {
			if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
				return fmt.Errorf("control character in archive path %q", name)
			}
		}
	}
	return nil
}

func archivePath(name string, directory bool) (string, error) {
	if directory && (name == "." || name == "./") {
		return ".", nil
	}
	name = strings.TrimPrefix(name, "./")
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	return name, validPath(name)
}

// caseKey chooses the same representative for characters in a Unicode simple
// fold orbit. Filesystem-exclusive creation also catches normalization aliases
// on normalizing volumes, including APFS.
func caseKey(name string) string {
	return strings.Map(func(r rune) rune {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		return min
	}, name)
}

func validateExports(bins map[string]string) error {
	if len(bins) == 0 || len(bins) > maxEntries {
		return fmt.Errorf("a bounded set of declared exports is required")
	}
	commands := make(map[string]string)
	for command, name := range bins {
		if err := validPath(command); err != nil || strings.Contains(command, "/") {
			return fmt.Errorf("invalid exported command %q", command)
		}
		if previous, exists := commands[caseKey(command)]; exists {
			return fmt.Errorf("colliding export commands %q and %q", previous, command)
		}
		commands[caseKey(command)] = command
		if err := validPath(name); err != nil {
			return err
		}
	}
	return nil
}

type node struct {
	directory bool
	explicit  bool
}

type extractor struct {
	root    *os.Root
	bounds  limits
	nodes   map[string]node
	aliases map[string]string
	members int
	total   int64
}

func (x *extractor) addMember() error {
	if x.members >= x.bounds.entries {
		return fmt.Errorf("too many archive members")
	}
	x.members++
	return nil
}

func (x *extractor) record(name string, directory, explicit bool) (bool, error) {
	key := caseKey(name)
	if prior, exists := x.aliases[key]; exists && prior != name {
		return false, fmt.Errorf("colliding archive paths %q and %q", prior, name)
	}
	if old, exists := x.nodes[name]; exists {
		if old.directory && directory && !(old.explicit && explicit) {
			if explicit && !old.explicit {
				x.nodes[name] = node{true, true}
			}
			return false, nil
		}
		return false, fmt.Errorf("duplicate or conflicting archive path %q", name)
	}
	if len(x.nodes) >= x.bounds.entries {
		return false, fmt.Errorf("too many materialized archive paths")
	}
	x.aliases[key] = name
	x.nodes[name] = node{directory, explicit}
	return true, nil
}

func (x *extractor) directory(name string, explicit bool) error {
	if name == "." {
		if explicit {
			_, err := x.record(".", true, true)
			return err
		}
		return nil
	}
	if err := x.directory(path.Dir(name), false); err != nil {
		return err
	}
	created, err := x.record(name, true, explicit)
	if err != nil {
		return err
	}
	if created {
		// Mkdir must exclusively create a directory. Existing directories
		// with different spellings indicate aliases or unexpected content.
		if err := x.root.Mkdir(name, 0700); err != nil {
			return fmt.Errorf("create archive directory %q: %w", name, err)
		}
	}
	info, err := x.root.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("unsafe archive directory %q", name)
	}
	return nil
}

func (x *extractor) file(name string, mode os.FileMode, size int64, src io.Reader) error {
	if err := x.addMember(); err != nil {
		return err
	}
	if size < 0 || size > x.bounds.member || size > x.bounds.payload-x.total {
		return fmt.Errorf("archive member exceeds payload limits: %q", name)
	}
	if err := x.directory(path.Dir(name), false); err != nil {
		return err
	}
	if _, err := x.record(name, false, true); err != nil {
		return err
	}
	// Keep only ordinary owner bits. The export pass separately sets owner
	// execute permission for each validated declared binary.
	file, err := x.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|mode.Perm()&0100)
	if err != nil {
		return fmt.Errorf("create archive member %q: %w", name, err)
	}
	_, copyErr := io.CopyN(file, src, size)
	if copyErr == nil {
		// Reading through EOF also checks zip CRCs and rejects mismatched
		// decompressed lengths. A tar reader ends at the member boundary.
		_, copyErr = io.CopyN(io.Discard, src, 1)
		if copyErr == nil {
			copyErr = fmt.Errorf("archive member exceeds declared size")
		} else if errors.Is(copyErr, io.EOF) {
			copyErr = nil
		}
	}
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return fmt.Errorf("extract archive member %q: %w", name, err)
	}
	x.total += size
	return nil
}

func (x *extractor) makeDirectory(name string, mode os.FileMode) error {
	if err := x.addMember(); err != nil {
		return err
	}
	if mode&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return fmt.Errorf("privileged archive directory %q", name)
	}
	return x.directory(name, true)
}

func (x *extractor) tarGzip(input io.Reader) error {
	buffered := bufio.NewReader(input)
	gz, err := gzip.NewReader(buffered)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)

	// Bound all decompressed bytes, not just file data. tar.Reader can
	// consume PAX/GNU metadata records internally before returning a header.
	stream := &io.LimitedReader{R: gz, N: x.bounds.payload + int64(x.bounds.entries)*8192 + 65536}
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		kind := header.Typeflag
		if kind != tar.TypeDir && kind != tar.TypeReg && kind != tar.TypeRegA {
			return fmt.Errorf("unsupported tar member %q (type %d)", header.Name, kind)
		}
		if header.Mode&06000 != 0 {
			return fmt.Errorf("privileged tar member %q", header.Name)
		}
		for key := range header.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return fmt.Errorf("unsupported sparse archive member %q", header.Name)
			}
		}
		name, err := archivePath(header.Name, kind == tar.TypeDir)
		if err != nil {
			return err
		}
		if kind == tar.TypeDir {
			if header.Size != 0 {
				return fmt.Errorf("nonempty archive directory %q", name)
			}
			err = x.makeDirectory(name, header.FileInfo().Mode())
		} else {
			err = x.file(name, header.FileInfo().Mode(), header.Size, reader)
		}
		if err != nil {
			return err
		}
	}
	// Tar permits padding after the end marker. Drain it, rejecting nonzero
	// trailing content and validating the gzip checksum/footer.
	var padding [8192]byte
	for {
		n, err := stream.Read(padding[:])
		for _, b := range padding[:n] {
			if b != 0 {
				return fmt.Errorf("unexpected data after tar end")
			}
		}
		if err != nil {
			if err != io.EOF {
				return err
			}
			break
		}
	}
	if stream.N == 0 {
		return fmt.Errorf("tar stream exceeds expansion limit")
	}
	if _, err := buffered.Peek(1); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("unexpected data after gzip member")
	}
	return nil
}

func (x *extractor) zip(input io.ReaderAt, size int64) error {
	if err := checkZipDirectory(input, size, x.bounds.entries); err != nil {
		return err
	}
	reader, err := zip.NewReader(input, size)
	if err != nil {
		return err
	}
	if len(reader.File) > x.bounds.entries {
		return fmt.Errorf("too many zip members")
	}
	for _, member := range reader.File {
		mode := member.Mode()
		if mode&(os.ModeSetuid|os.ModeSetgid) != 0 || !mode.IsDir() && !mode.IsRegular() {
			return fmt.Errorf("unsupported zip member %q", member.Name)
		}
		name, err := archivePath(member.Name, mode.IsDir())
		if err != nil {
			return err
		}
		if mode.IsDir() {
			if member.UncompressedSize64 != 0 {
				return fmt.Errorf("nonempty zip directory %q", name)
			}
			if err := x.makeDirectory(name, mode); err != nil {
				return err
			}
			continue
		}
		if member.UncompressedSize64 > uint64(x.bounds.member) {
			return fmt.Errorf("zip member exceeds expansion limit: %q", name)
		}
		stream, err := member.Open()
		if err != nil {
			return err
		}
		if err = errors.Join(x.file(name, mode, int64(member.UncompressedSize64), stream), stream.Close()); err != nil {
			return err
		}
	}
	return nil
}

func verifyExports(root *os.Root, bins map[string]string, activate bool) error {
	for command, name := range bins {
		if err := verifyExactPath(root, name); err != nil {
			return fmt.Errorf("unsafe export %q: %w", command, err)
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || info.Size() <= 0 || info.Size() > maxMemberBytes {
			return fmt.Errorf("export %q is not a bounded regular file", command)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return fmt.Errorf("export %q is hardlinked", command)
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) {
			file.Close()
			return fmt.Errorf("export %q changed while opening", command)
		}
		err = verifyMachO(file, info.Size())
		if err == nil {
			if activate {
				err = file.Chmod(0700)
			} else if info.Mode().Perm()&0100 == 0 {
				err = fmt.Errorf("missing executable permission")
			}
		}
		if err = errors.Join(err, file.Close()); err != nil {
			return fmt.Errorf("invalid export %q: %w", command, err)
		}
	}
	return nil
}

// Directory entry enumeration is necessary on case-insensitive and
// normalizing filesystems: even Lstat of a differently spelled name can
// resolve to the same physical entry. Read in bounded batches.
func verifyExactPath(root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	parent := "."
	for i, part := range parts {
		dir, err := root.Open(parent)
		if err != nil {
			return err
		}
		var found bool
		var examined int
		for !found {
			entries, readErr := dir.ReadDir(128)
			examined += len(entries)
			if examined > maxEntries {
				dir.Close()
				return fmt.Errorf("too many directory entries")
			}
			for _, entry := range entries {
				if entry.Name() == part {
					found = true
					break
				}
			}
			if readErr != nil {
				if readErr != io.EOF {
					dir.Close()
					return readErr
				}
				break
			}
		}
		if err := dir.Close(); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("missing exact path component %q", part)
		}
		parent = path.Join(parent, part)
		info, err := root.Lstat(parent)
		if err != nil {
			return err
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("unsafe parent %q", parent)
		}
	}
	return nil
}

// InspectExecutables safely extracts a verified archive into an explicitly
// supplied empty private staging directory and returns exact arm64 Mach-O
// executable member names. No member is executed or given new permissions.
func InspectExecutables(asset *os.File, name, dest string) ([]string, error) {
	if err := materializeFile(asset, name, dest, nil, defaultLimits, true); err != nil {
		return nil, err
	}
	root, err := openPhysicalRoot(dest)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var members []string
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected inspected member type")
		}
		f, err := root.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if verifyMachO(f, info.Size()) == nil {
			members = append(members, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, errors.New("release archive has no supported arm64 executable")
	}
	return members, nil
}
