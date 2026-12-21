package archive

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	mach32      = 0xfeedface
	mach64      = 0xfeedfacf
	fat32       = 0xcafebabe
	fat64       = 0xcafebabf
	cpuARM64    = 0x0100000c
	mhExecute   = 2
	maxMachCmds = 65536
	maxMachSize = 16 << 20
)

type machSlice struct {
	offset, size int64
	cpu, subtype uint32
}

// verifyMachO reads only bounded headers and load command data from untrusted
// input. It deliberately does not load symbol tables, run the executable, or
// attempt to replace macOS code-signature and loader checks.
func verifyMachO(src io.ReaderAt, size int64) error {
	var magic [4]byte
	if _, err := src.ReadAt(magic[:], 0); err != nil {
		return err
	}
	switch binary.BigEndian.Uint32(magic[:]) {
	case fat32:
		return verifyFatMachO(src, size, false)
	case fat64:
		return verifyFatMachO(src, size, true)
	default:
		_, _, arm, err := verifyThinMachO(src, size)
		if err != nil {
			return err
		}
		if !arm {
			return fmt.Errorf("Mach-O executable does not contain arm64")
		}
		return nil
	}
}

func verifyFatMachO(src io.ReaderAt, size int64, is64 bool) error {
	var countBytes [4]byte
	if _, err := src.ReadAt(countBytes[:], 4); err != nil {
		return err
	}
	count := binary.BigEndian.Uint32(countBytes[:])
	if count == 0 || count > 64 {
		return fmt.Errorf("invalid Mach-O architecture count")
	}
	memberSize := int64(20)
	if is64 {
		memberSize = 32
	}
	headerSize := 8 + memberSize*int64(count)
	if headerSize > size {
		return fmt.Errorf("truncated Mach-O fat header")
	}

	seen := make(map[[2]uint32]bool)
	var slices []machSlice
	hasARM64 := false
	for i := uint32(0); i < count; i++ {
		var entry [32]byte
		if _, err := src.ReadAt(entry[:memberSize], 8+memberSize*int64(i)); err != nil {
			return err
		}
		cpu := binary.BigEndian.Uint32(entry[:4])
		subtype := binary.BigEndian.Uint32(entry[4:8])
		offset := uint64(binary.BigEndian.Uint32(entry[8:12]))
		sliceSize := uint64(binary.BigEndian.Uint32(entry[12:16]))
		align := binary.BigEndian.Uint32(entry[16:20])
		if is64 {
			offset = binary.BigEndian.Uint64(entry[8:16])
			sliceSize = binary.BigEndian.Uint64(entry[16:24])
			align = binary.BigEndian.Uint32(entry[24:28])
			if binary.BigEndian.Uint32(entry[28:32]) != 0 {
				return fmt.Errorf("invalid reserved Mach-O architecture field")
			}
		}
		if offset < uint64(headerSize) || offset > uint64(size) || sliceSize == 0 || sliceSize > uint64(size)-offset || align > 31 || offset%(uint64(1)<<align) != 0 {
			return fmt.Errorf("out-of-bounds Mach-O architecture slice")
		}
		if seen[[2]uint32{cpu, subtype}] {
			return fmt.Errorf("duplicate Mach-O architecture")
		}
		seen[[2]uint32{cpu, subtype}] = true
		s := machSlice{int64(offset), int64(sliceSize), cpu, subtype}
		for _, prior := range slices {
			if prior.offset < s.offset+s.size && s.offset < prior.offset+prior.size {
				return fmt.Errorf("overlapping Mach-O architecture slices")
			}
		}
		slices = append(slices, s)

		member := io.NewSectionReader(src, s.offset, s.size)
		innerCPU, innerSubtype, arm, err := verifyThinMachO(member, s.size)
		if err != nil {
			return err
		}
		if s.cpu != innerCPU || s.subtype != innerSubtype {
			return fmt.Errorf("Mach-O architecture table disagrees with member")
		}
		hasARM64 = hasARM64 || arm
	}
	if !hasARM64 {
		return fmt.Errorf("universal Mach-O executable does not contain arm64")
	}
	return nil
}

func verifyThinMachO(src io.ReaderAt, size int64) (cpu, subtype uint32, arm bool, err error) {
	var header [32]byte
	if _, err = src.ReadAt(header[:28], 0); err != nil {
		return
	}
	var order binary.ByteOrder = binary.LittleEndian
	magic := order.Uint32(header[:])
	if magic != mach64 && magic != mach32 {
		order = binary.BigEndian
		magic = order.Uint32(header[:])
	}
	if magic != mach64 && magic != mach32 {
		err = fmt.Errorf("not a Mach-O executable")
		return
	}
	headerSize := int64(28)
	if magic == mach64 {
		headerSize = 32
	}
	cpu = order.Uint32(header[4:8])
	subtype = order.Uint32(header[8:12])
	arm = cpu == cpuARM64
	if arm && (magic != mach64 || order != binary.LittleEndian) {
		err = fmt.Errorf("invalid arm64 Mach-O byte order or width")
		return
	}
	if order.Uint32(header[12:16]) != mhExecute {
		err = fmt.Errorf("Mach-O image is not an executable")
		return
	}
	count := order.Uint32(header[16:20])
	cmdBytes := int64(order.Uint32(header[20:24]))
	if size < headerSize || count > maxMachCmds || cmdBytes > maxMachSize || cmdBytes < 8*int64(count) || cmdBytes > size-headerSize {
		err = fmt.Errorf("invalid Mach-O load command bounds")
		return
	}

	// Read each command's bounds, including platform markers; keep allocation
	// independent of untrusted command lengths. A complete loader validation
	// belongs to macOS, not package extraction.
	at := headerSize
	end := at + cmdBytes
	for i := uint32(0); i < count; i++ {
		if end-at < 8 {
			err = fmt.Errorf("truncated Mach-O load command")
			return
		}
		var command [24]byte
		if _, err = src.ReadAt(command[:8], at); err != nil {
			return
		}
		kind := order.Uint32(command[:4])
		length := int64(order.Uint32(command[4:8]))
		if length < 8 || length > end-at || length%4 != 0 || magic == mach64 && length%8 != 0 {
			err = fmt.Errorf("invalid Mach-O load command size")
			return
		}
		const (
			lcBuildVersion = 0x32
			lcVersionIOS   = 0x25
			lcVersionTVOS  = 0x2f
			lcVersionWatch = 0x30
		)
		if arm {
			switch kind {
			case lcBuildVersion:
				if length < 24 {
					err = fmt.Errorf("truncated Mach-O platform command")
					return
				}
				if _, err = src.ReadAt(command[:24], at); err != nil {
					return
				}
				if order.Uint32(command[8:12]) != 1 {
					err = fmt.Errorf("Mach-O executable targets a platform other than macOS")
					return
				}
				if int64(order.Uint32(command[20:24]))*8 > length-24 {
					err = fmt.Errorf("invalid Mach-O build tool bounds")
					return
				}
			case lcVersionIOS, lcVersionTVOS, lcVersionWatch:
				err = fmt.Errorf("Mach-O executable targets a platform other than macOS")
				return
			}
		}
		at += length
	}
	if at != end {
		err = fmt.Errorf("Mach-O load command count mismatch")
	}
	return
}
