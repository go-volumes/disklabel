// Package disklabel reads, validates and grows an OpenBSD disklabel(5), with
// no OS calls: the disk is an [io.ReaderAt] and an [io.WriterAt].
//
// The label is the one OpenBSD/amd64 and /arm64 keep in an MBR partition of
// type 0xA6: little-endian, in the second sector of that partition
// (sys/sys/disklabel.h, sys/arch/amd64/include/disklabel.h and
// sys/kern/subr_disk.c). Finding that MBR partition, and enlarging it, is the
// business of a partition table library; this package takes its first sector
// and its size.
//
// All sector numbers are [SectorSize] bytes. A label declaring another sector
// size is refused.
package disklabel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// SectorSize is the only sector size supported.
	SectorSize = 512
	// MaxPartitions is the number of partition slots of an on-disk label
	// (MAXPARTITIONS16).
	MaxPartitions = 16
	// RawPartition is the slot of the 'c' partition, which covers the whole
	// disk (RAW_PART).
	RawPartition = 2
	// MaxSectors is the largest sector number a label holds (MAXDISKSIZE).
	MaxSectors = 0x7fffffffffff
)

// Filesystem types of a partition (FS_* in sys/sys/disklabel.h).
const (
	FSUnused = 0
	FSSwap   = 1
	FSBSDFFS = 7
)

const (
	magic      = 0x82564557
	version    = 1
	entrySize  = 16
	entriesOff = 148

	offMagic       = 0
	offSecSize     = 40
	offNSectors    = 44
	offSecPerCyl   = 56
	offSecPerUnit  = 60
	offUID         = 64
	offBoundStartH = 76
	offBoundEndH   = 78
	offBoundStart  = 80
	offBoundEnd    = 84
	offFlags       = 88
	offSecPerUnitH = 112
	offVersion     = 114
	offMagic2      = 132
	offChecksum    = 136
	offNPartitions = 138

	// flagExtracted is D_EXTRACT: the label holds only some of the slots of a
	// larger one.
	flagExtracted = 0x01
)

// Errors returned by [Read] and [PlanGrow]. Each wraps [ErrDisklabel].
var (
	// ErrDisklabel is the root of every error of this package.
	ErrDisklabel = errors.New("disklabel")
	// ErrNoLabel means the sector holds no label: no magic numbers.
	ErrNoLabel = fmt.Errorf("%w: no label", ErrDisklabel)
	// ErrByteOrder means the label is big-endian, which is not supported.
	ErrByteOrder = fmt.Errorf("%w: byte-swapped label", ErrDisklabel)
	// ErrMalformed means a label that cannot be trusted: wrong checksum,
	// impossible field or partition, or unreadable sector.
	ErrMalformed = fmt.Errorf("%w: malformed label", ErrDisklabel)
	// ErrSectorSize means a sector size other than [SectorSize].
	ErrSectorSize = fmt.Errorf("%w: unsupported sector size", ErrDisklabel)
	// ErrOverlap means two partitions share sectors.
	ErrOverlap = fmt.Errorf("%w: partitions overlap", ErrDisklabel)
	// ErrBounds means the label's OpenBSD area does not match the one given.
	ErrBounds = fmt.Errorf("%w: label bounds do not match the OpenBSD area", ErrDisklabel)
	// ErrBeyondDisk means the area or a partition ends after the disk.
	ErrBeyondDisk = fmt.Errorf("%w: ends beyond the disk", ErrDisklabel)
	// ErrNoPartition means there is no partition to grow.
	ErrNoPartition = fmt.Errorf("%w: no partition to grow", ErrDisklabel)
	// ErrNotFFS means the last partition is not of type 4.2BSD.
	ErrNotFFS = fmt.Errorf("%w: last partition is not 4.2BSD", ErrDisklabel)
	// ErrShrink means the new area would cut a partition or the bounds.
	ErrShrink = fmt.Errorf("%w: nothing is ever shrunk", ErrDisklabel)
	// ErrExtracted means a label extracted from a larger one (D_EXTRACT):
	// partitions it does not list could lie after the last one it does.
	ErrExtracted = fmt.Errorf("%w: extracted from a larger label", ErrDisklabel)
	// ErrUnplanned means a [Growth] that [PlanGrow] did not return, or a
	// [BSDGrowth] that [PlanGrowVariant] did not.
	ErrUnplanned = fmt.Errorf("%w: growth was not planned", ErrDisklabel)
)

// Partition is one slot of a label. A slot with a zero Size is unused.
type Partition struct {
	Offset, Size uint64 // in sectors, from the start of the disk
	FSType       uint8
}

// End returns the first sector after the partition.
func (p Partition) End() uint64 { return p.Offset + p.Size }

// Label is a parsed and validated disklabel.
type Label struct {
	// Sectors is the disk size recorded in the label. The kernel replaces it
	// with the real one when it reads the label.
	Sectors uint64
	// BoundStart and BoundEnd delimit the OpenBSD area: [BoundStart, BoundEnd).
	BoundStart, BoundEnd uint64
	// UID is the disklabel unique identifier (DUID).
	UID [8]byte
	// NPartitions is the number of slots the label declares.
	NPartitions int
	// Partitions holds the declared slots; the others are zero.
	Partitions [MaxPartitions]Partition

	sector [SectorSize]byte
}

// Name returns the letter of partition slot i.
func Name(i int) byte { return 'a' + byte(i) }

// labelSector returns the sector holding the label of the area that starts at
// areaStart (DOS_LABELSECTOR after it).
func labelSector(areaStart uint64) uint64 { return areaStart + 1 }

// Read reads and validates the label of the OpenBSD area whose first sector is
// areaStart. It makes one whole, aligned sector read, so r may be a raw disk
// device.
//
// Partitions must not overlap one another ('c' apart). They are not required
// to lie within the bounds: foreign partitions outside the OpenBSD area have
// entries too.
//
// A label marked as extracted from a larger one (D_EXTRACT) is read as any
// other, although it may not list every partition: [PlanGrow] refuses it, and a
// caller of Read who relies on the list being complete cannot.
func Read(r io.ReaderAt, areaStart uint64) (Label, error) {
	if areaStart >= MaxSectors {
		return Label{}, fmt.Errorf("%w: area starting at sector %d", ErrBeyondDisk, areaStart)
	}
	var sector [SectorSize]byte
	if _, err := r.ReadAt(sector[:], int64(labelSector(areaStart)*SectorSize)); err != nil {
		return Label{}, fmt.Errorf("%w: read sector %d: %w", ErrMalformed, labelSector(areaStart), err)
	}
	return parse(sector)
}

func parse(sector [SectorSize]byte) (Label, error) {
	le := binary.LittleEndian
	s := sector[:]
	m1, m2 := le.Uint32(s[offMagic:]), le.Uint32(s[offMagic2:])
	if m1 != magic || m2 != magic {
		if binary.BigEndian.Uint32(s[offMagic:]) == magic {
			return Label{}, ErrByteOrder
		}
		return Label{}, ErrNoLabel
	}
	// Bounds the checksum and the partition loop below to the sector.
	n := int(le.Uint16(s[offNPartitions:]))
	if n <= RawPartition || n > MaxPartitions {
		return Label{}, fmt.Errorf("%w: %d partitions", ErrMalformed, n)
	}
	if sum := checksum(s[:entriesOff+n*entrySize]); sum != 0 {
		return Label{}, fmt.Errorf("%w: checksum off by %#04x", ErrMalformed, sum)
	}
	if v := le.Uint16(s[offVersion:]); v != version {
		return Label{}, fmt.Errorf("%w: version %d", ErrMalformed, v)
	}
	if size := le.Uint32(s[offSecSize:]); size != SectorSize {
		return Label{}, fmt.Errorf("%w: %d bytes", ErrSectorSize, size)
	}
	if le.Uint32(s[offNSectors:]) == 0 || le.Uint32(s[offSecPerCyl:]) == 0 {
		return Label{}, fmt.Errorf("%w: zero geometry", ErrMalformed)
	}
	l := Label{
		Sectors:     join(le.Uint16(s[offSecPerUnitH:]), le.Uint32(s[offSecPerUnit:])),
		BoundStart:  join(le.Uint16(s[offBoundStartH:]), le.Uint32(s[offBoundStart:])),
		BoundEnd:    join(le.Uint16(s[offBoundEndH:]), le.Uint32(s[offBoundEnd:])),
		NPartitions: n,
		sector:      sector,
	}
	copy(l.UID[:], s[offUID:])
	if l.BoundStart > l.BoundEnd || l.BoundEnd > MaxSectors || l.Sectors > MaxSectors {
		return Label{}, fmt.Errorf("%w: bounds [%d,%d) on %d sectors",
			ErrMalformed, l.BoundStart, l.BoundEnd, l.Sectors)
	}
	for i := 0; i < n; i++ {
		e := s[entriesOff+i*entrySize:]
		p := Partition{
			Size:   join(le.Uint16(e[10:]), le.Uint32(e[0:])),
			Offset: join(le.Uint16(e[8:]), le.Uint32(e[4:])),
			FSType: e[12],
		}
		// Both are below 2^48, so End cannot wrap around.
		if p.Size != 0 && p.End() > MaxSectors {
			return Label{}, fmt.Errorf("%w: partition %c ends at sector %d", ErrMalformed, Name(i), p.End())
		}
		l.Partitions[i] = p
	}
	// The kernel forces 'c' to start at 0; a label saying otherwise was not
	// written by OpenBSD.
	if c := l.Partitions[RawPartition]; c.Offset != 0 {
		return Label{}, fmt.Errorf("%w: partition c starts at sector %d", ErrMalformed, c.Offset)
	}
	for i, p := range l.Partitions {
		for j, q := range l.Partitions[:i] {
			if i == RawPartition || j == RawPartition || p.Size == 0 || q.Size == 0 {
				continue
			}
			if p.Offset < q.End() && q.Offset < p.End() {
				return Label{}, fmt.Errorf("%w: %c [%d,%d) and %c [%d,%d)",
					ErrOverlap, Name(j), q.Offset, q.End(), Name(i), p.Offset, p.End())
			}
		}
	}
	return l, nil
}

func join(hi uint16, lo uint32) uint64 { return uint64(hi)<<32 | uint64(lo) }

// checksum is the kernel's dkcksum: the exclusive or of the 16-bit words up to
// the last declared partition, zero for a valid label.
func checksum(b []byte) (sum uint16) {
	for i := 0; i+1 < len(b); i += 2 {
		sum ^= binary.LittleEndian.Uint16(b[i:])
	}
	return sum
}

// Last returns the slot of the partition, other than 'c', that ends last.
func (l Label) Last() (index int, ok bool) {
	var end uint64
	for i, p := range l.Partitions {
		if i != RawPartition && p.Size != 0 && p.End() > end {
			index, end, ok = i, p.End(), true
		}
	}
	return index, ok
}
