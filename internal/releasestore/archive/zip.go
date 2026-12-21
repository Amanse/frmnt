package archive

import (
	"encoding/binary"
	"fmt"
	"io"
)

const maxZipDirectory = 32 << 20

// Validate the end-of-central-directory record before invoking archive/zip.
// This bounds central-directory metadata before the library allocates a File
// per header. ZIP64 and multi-disk archives are unnecessary for our size cap.
func checkZipDirectory(input io.ReaderAt, size int64, entries int) error {
	const endSize = 22
	if size < endSize {
		return fmt.Errorf("truncated zip archive")
	}
	length := min(size, int64(endSize+65535))
	tail := make([]byte, length)
	if _, err := input.ReadAt(tail, size-length); err != nil {
		return err
	}
	for i := len(tail) - endSize; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:]) != 0x06054b50 {
			continue
		}
		end := tail[i:]
		comment := int(binary.LittleEndian.Uint16(end[20:]))
		if len(end) != endSize+comment {
			return fmt.Errorf("ambiguous zip end record")
		}
		disk := binary.LittleEndian.Uint16(end[4:])
		directoryDisk := binary.LittleEndian.Uint16(end[6:])
		diskCount := binary.LittleEndian.Uint16(end[8:])
		count := binary.LittleEndian.Uint16(end[10:])
		directorySize := int64(binary.LittleEndian.Uint32(end[12:]))
		offset := int64(binary.LittleEndian.Uint32(end[16:]))
		if disk != 0 || directoryDisk != 0 || diskCount != count || count == 65535 || directorySize == 0xffffffff || offset == 0xffffffff {
			return fmt.Errorf("unsupported multi-disk or ZIP64 archive")
		}
		if int(count) > entries || directorySize > maxZipDirectory || directorySize < int64(count)*46 {
			return fmt.Errorf("zip central directory exceeds limits")
		}
		if offset+directorySize != size-length+int64(i) {
			return fmt.Errorf("invalid zip central directory location")
		}
		// Confirm the declared count matches the physical central directory.
		// A forged small count cannot otherwise limit archive/zip's allocations.
		var header [46]byte
		at := offset
		endAt := offset + directorySize
		for n := uint16(0); n < count; n++ {
			if endAt-at < int64(len(header)) {
				return fmt.Errorf("truncated zip central directory")
			}
			if _, err := input.ReadAt(header[:], at); err != nil {
				return err
			}
			if binary.LittleEndian.Uint32(header[:]) != 0x02014b50 {
				return fmt.Errorf("invalid zip central directory header")
			}
			name := int64(binary.LittleEndian.Uint16(header[28:]))
			extra := int64(binary.LittleEndian.Uint16(header[30:]))
			comment := int64(binary.LittleEndian.Uint16(header[32:]))
			if name == 0 || name > maxPathBytes {
				return fmt.Errorf("invalid zip member filename length")
			}
			at += int64(len(header)) + name + extra + comment
			if at > endAt {
				return fmt.Errorf("truncated zip central directory entry")
			}
		}
		if at != endAt {
			return fmt.Errorf("zip central directory entry count mismatch")
		}
		return nil
	}
	return fmt.Errorf("zip archive has no valid end record")
}
