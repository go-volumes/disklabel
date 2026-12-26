package disklabel

// The FreeBSD and NetBSD labels (sys/sys/disk/bsd.h and sys/sys/disklabel.h).
// The two are the same structure, and the OpenBSD one has the same size and
// magic numbers with another meaning for some fields: the u32 FreeBSD and
// NetBSD call p_fsize holds the high bits of offset and size on OpenBSD.
// Nothing in the bytes says which system wrote them, so the caller says it.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Variant is the system whose rules a FreeBSD or NetBSD label follows.
type Variant uint8

const (
	// OpenBSD is the label of [Read] and [PlanGrow]; [ReadVariant] refuses it.
	OpenBSD Variant = iota + 1
	// FreeBSD is the label of a legacy MBR install, in a slice of type 0xA5.
	FreeBSD
	// NetBSD is the label of NetBSD on x86: 'd' is the whole disk and 'c' the
	// NetBSD area.
	NetBSD
	// NetBSDRawC is the label of the NetBSD ports whose whole disk partition
	// is 'c', such as arm.
	NetBSDRawC
)

// MBR partition types that hold a label.
const (
	mbrFreeBSD = 0xA5
	mbrOpenBSD = 0xA6
	mbrNetBSD  = 0xA9
)

// VariantOf returns the variant an MBR partition type announces. For 0xA9 it
// is [NetBSD], the x86 layout; a caller on another port passes [NetBSDRawC]
// itself.
func VariantOf(mbrType uint8) (v Variant, ok bool) {
	switch mbrType {
	case mbrFreeBSD:
		return FreeBSD, true
	case mbrOpenBSD:
		return OpenBSD, true
	case mbrNetBSD:
		return NetBSD, true
	}
	return 0, false
}

const (
	// MaxBSDPartitions is the largest number of slots read: 20 is FreeBSD's
	// limit, NetBSD stops at [MaxPartitions].
	MaxBSDPartitions = 20
	minFreeBSDSlots  = 8

	// The NetBSD kernel looks for a label at every fourth byte of three
	// sectors, as far as a whole 16 slot label still fits (validate_label).
	scanSectors = 3
	scanLast    = scanSectors*SectorSize - (entriesOff + MaxPartitions*entrySize)
	maxSector32 = 1<<32 - 1
)

// Errors of [ReadVariant] and [PlanGrowVariant], besides those of [Read].
var (
	// ErrVariant means a variant these functions do not handle, or a label that
	// is visibly of another one than the caller named.
	ErrVariant = fmt.Errorf("%w: wrong or unknown variant", ErrDisklabel)
	// ErrNotAtomic means a copy of the label that lies across two sectors and
	// whose growth changes both: an interrupted write could leave it with a
	// wrong checksum, which nothing could repair by planning again.
	ErrNotAtomic = fmt.Errorf("%w: a label copy would need two sector writes", ErrDisklabel)
	// ErrOutsideSlice means a partition that does not fit in its MBR partition.
	ErrOutsideSlice = fmt.Errorf("%w: partition outside its slice", ErrDisklabel)
	// ErrDisagree means a disk with several NetBSD labels that differ.
	ErrDisagree = fmt.Errorf("%w: the labels disagree", ErrDisklabel)
	// ErrTooBig means a disk or slice too large for 32-bit sector numbers.
	ErrTooBig = fmt.Errorf("%w: beyond 32-bit sector numbers", ErrDisklabel)
)

// BSDLabel is a parsed and validated FreeBSD or NetBSD label.
type BSDLabel struct {
	Variant Variant
	// Sectors is the size recorded in the label: the slice for FreeBSD, the
	// disk for NetBSD.
	Sectors uint64
	// NPartitions is the number of slots the label declares.
	NPartitions int
	// Partitions holds the declared slots; the others are zero. Offsets are
	// from the start of the disk, whichever way the label writes them.
	Partitions [MaxBSDPartitions]Partition
}

// raw returns the slot of the partition that covers the whole disk or slice.
func (v Variant) raw() int {
	if v == NetBSD {
		return 3 // 'd'
	}
	return RawPartition
}

// inner reports whether slot i is a partition proper, not one of those that
// stand for the disk or for the NetBSD area.
func (v Variant) inner(i int) bool {
	return i != v.raw() && i != RawPartition
}

// labelAt is one copy of a label on the disk.
type labelAt struct {
	pos   uint64 // in bytes
	bytes []byte // up to the last declared slot
}

// slots returns how many slots a variant may declare.
func (v Variant) slots() (lo, hi int) {
	if v == FreeBSD {
		return minFreeBSDSlots, MaxBSDPartitions
	}
	return v.raw() + 1, MaxPartitions
}

// check validates the label that starts b and begins with both magic numbers,
// and cuts it after its last declared slot. b holds the variant's largest
// label.
func (v Variant) check(b []byte) ([]byte, error) {
	le := binary.LittleEndian
	n := int(le.Uint16(b[offNPartitions:]))
	lo, hi := v.slots()
	// Bounds the checksum and every later loop over the slots.
	if n < lo || n > hi {
		return nil, fmt.Errorf("%w: %d partitions", ErrMalformed, n)
	}
	b = b[:entriesOff+n*entrySize]
	if sum := checksum(b); sum != 0 {
		return nil, fmt.Errorf("%w: checksum off by %#04x", ErrMalformed, sum)
	}
	if size := le.Uint32(b[offSecSize:]); size != SectorSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrSectorSize, size)
	}
	// Bytes 112 to 132 are d_spare on FreeBSD and NetBSD, left zero; OpenBSD
	// keeps its d_version, 1, at 114.
	if le.Uint16(b[offVersion:]) == version {
		return nil, fmt.Errorf("%w: an OpenBSD label", ErrVariant)
	}
	return b, nil
}

// labelled reports whether a label starts b.
func labelled(b []byte) (bool, error) {
	le, be := binary.LittleEndian, binary.BigEndian
	switch {
	case le.Uint32(b[offMagic:]) == magic && le.Uint32(b[offMagic2:]) == magic:
		return true, nil
	case be.Uint32(b[offMagic:]) == magic && be.Uint32(b[offMagic2:]) == magic:
		return false, ErrByteOrder
	}
	return false, nil
}

func readSectors(r io.ReaderAt, sector uint64, b []byte) error {
	if _, err := r.ReadAt(b, int64(sector*SectorSize)); err != nil {
		return fmt.Errorf("%w: read sector %d: %w", ErrMalformed, sector, err)
	}
	return nil
}

// find returns every copy of the label: for FreeBSD the one in the second
// sector of the slice, for NetBSD all those the kernel could read, at the
// start of each area and of the disk.
func (v Variant) find(r io.ReaderAt, start uint64, others []uint64) ([]labelAt, error) {
	if v == FreeBSD {
		b := make([]byte, SectorSize)
		if err := readSectors(r, labelSector(start), b); err != nil {
			return nil, err
		}
		ok, err := labelled(b)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNoLabel
		}
		if b, err = v.check(b); err != nil {
			return nil, err
		}
		return []labelAt{{labelSector(start) * SectorSize, b}}, nil
	}
	var found []labelAt
	seen := map[uint64]bool{}
	for _, s := range append(append([]uint64{start}, others...), 0) {
		if s > maxSector32 {
			return nil, fmt.Errorf("%w: area at sector %d", ErrTooBig, s)
		}
		window := make([]byte, scanSectors*SectorSize)
		if err := readSectors(r, s, window); err != nil {
			return nil, err
		}
		for off := 0; off <= scanLast; off += 4 {
			pos := s*SectorSize + uint64(off)
			ok, err := labelled(window[off:])
			if err != nil {
				return nil, err
			}
			if !ok || seen[pos] {
				continue
			}
			b, err := v.check(window[off:])
			if err != nil {
				return nil, err
			}
			seen[pos] = true
			found = append(found, labelAt{pos, b})
		}
	}
	if len(found) == 0 {
		return nil, ErrNoLabel
	}
	return found, nil
}

// decode reads a checked copy. start and sectors are the slice.
func (v Variant) decode(b []byte, start, sectors uint64) (BSDLabel, error) {
	le := binary.LittleEndian
	l := BSDLabel{
		Variant:     v,
		Sectors:     uint64(le.Uint32(b[offSecPerUnit:])),
		NPartitions: (len(b) - entriesOff) / entrySize,
	}
	for i := range l.NPartitions {
		e := b[entriesOff+i*entrySize:]
		l.Partitions[i] = Partition{
			Size:   uint64(le.Uint32(e[0:])),
			Offset: uint64(le.Uint32(e[4:])),
			FSType: e[12],
		}
	}
	raw := l.Partitions[v.raw()]
	if v == FreeBSD {
		// As g_part_bsd.c does: the offset of 'c' is taken from all of them,
		// so that absolute and relative labels read the same.
		if raw.Size == 0 {
			return BSDLabel{}, fmt.Errorf("%w: partition c is unused", ErrMalformed)
		}
		for i, p := range l.Partitions {
			if p.Size == 0 {
				l.Partitions[i].Offset = 0
				continue
			}
			if p.Offset < raw.Offset {
				return BSDLabel{}, fmt.Errorf("%w: partition %c starts below c", ErrOutsideSlice, Name(i))
			}
			rel := p.Offset - raw.Offset
			if rel+p.Size > sectors {
				return BSDLabel{}, fmt.Errorf("%w: partition %c ends at %d of %d",
					ErrOutsideSlice, Name(i), rel+p.Size, sectors)
			}
			l.Partitions[i].Offset = start + rel
		}
	} else if raw.Offset != 0 || raw.Size == 0 {
		return BSDLabel{}, fmt.Errorf("%w: raw partition %c is [%d,+%d)",
			ErrMalformed, Name(v.raw()), raw.Offset, raw.Size)
	} else {
		// NetBSD offsets are from the start of the disk, so no filesystem or
		// swap lies across the start of the MBR partition. One that does is
		// counted from there: a FreeBSD label with relative offsets.
		for i, p := range l.Partitions {
			if v.inner(i) && p.FSType != FSUnused && p.Offset < start && p.End() > start {
				return BSDLabel{}, fmt.Errorf("%w: partition %c [%d,%d) lies across sector %d, where the area starts",
					ErrVariant, Name(i), p.Offset, p.End(), start)
			}
		}
	}
	for i, p := range l.Partitions {
		for j, q := range l.Partitions[:i] {
			if !v.inner(i) || !v.inner(j) || p.Size == 0 || q.Size == 0 {
				continue
			}
			if p.Offset < q.End() && q.Offset < p.End() {
				return BSDLabel{}, fmt.Errorf("%w: %c [%d,%d) and %c [%d,%d)",
					ErrOverlap, Name(j), q.Offset, q.End(), Name(i), p.Offset, p.End())
			}
		}
	}
	return l, nil
}

func (v Variant) validate(area Area) error {
	if v != FreeBSD && v != NetBSD && v != NetBSDRawC {
		return fmt.Errorf("%w: %d", ErrVariant, v)
	}
	// Ordered so that no sum can wrap around.
	if area.DiskSectors > maxSector32 {
		return fmt.Errorf("%w: disk of %d sectors", ErrTooBig, area.DiskSectors)
	}
	if area.Start >= area.DiskSectors || area.Sectors > area.DiskSectors-area.Start {
		return fmt.Errorf("%w: area of %d sectors at %d, disk of %d",
			ErrBeyondDisk, area.Sectors, area.Start, area.DiskSectors)
	}
	return nil
}

// ReadVariant reads and validates the label of the FreeBSD or NetBSD area.
// The variant is never guessed from the bytes.
//
// For NetBSD, others are the first sectors of all the other MBR partitions of
// type 0xA9, those inside extended partitions included: an omitted one cannot
// be detected, and keeps its old label. The kernel may read a label in any of them or at the start of the
// disk, at any fourth byte of the first three sectors: all that are found must
// be identical. FreeBSD ignores others.
//
// A wrong checksum is refused, although the FreeBSD kernel does not check it.
//
// A wrong variant is refused where the label shows it: an OpenBSD label by its
// version field, a FreeBSD label with relative offsets named NetBSD by a
// partition lying across the start of the area. This is not always possible.
func ReadVariant(r io.ReaderAt, v Variant, area Area, others ...uint64) (BSDLabel, error) {
	if err := v.validate(area); err != nil {
		return BSDLabel{}, err
	}
	copies, err := v.find(r, area.Start, others)
	if err != nil {
		return BSDLabel{}, err
	}
	for _, c := range copies[1:] {
		if !bytes.Equal(c.bytes, copies[0].bytes) {
			return BSDLabel{}, fmt.Errorf("%w: at bytes %d and %d", ErrDisagree, copies[0].pos, c.pos)
		}
	}
	return v.decode(copies[0].bytes, area.Start, area.Sectors)
}

// BSDGrowth is a validated enlargement of the last partition of a FreeBSD or
// NetBSD label, made by [PlanGrowVariant] and applied by [BSDGrowth.Apply].
type BSDGrowth struct {
	// Index is the slot of the partition being grown.
	Index int
	// Offset is its first sector, from the start of the disk. It never changes.
	Offset uint64
	// OldSize and NewSize are its size before and after, in sectors.
	OldSize, NewSize uint64

	planned bool
	writes  []sectorWrite
}

type sectorWrite struct {
	at    int64
	bytes []byte
}

// Changed reports whether [BSDGrowth.Apply] has anything to write.
func (g BSDGrowth) Changed() bool { return len(g.writes) > 0 }

// Apply writes the sectors that hold a copy of the label, one aligned write of
// [SectorSize] bytes each, one for each copy at most. It writes nothing for a
// plan that changes nothing. A value that [PlanGrowVariant] did not return (the
// zero BSDGrowth, one built by hand) is refused with [ErrUnplanned]. The caller has the duties of [Growth.Apply], with DIOCWDINFO or
// disklabel(8) on NetBSD. A running FreeBSD refuses raw writes to a disk in
// use: use gpart(8) there.
func (g BSDGrowth) Apply(w io.WriterAt) error {
	if !g.planned {
		return ErrUnplanned
	}
	for _, s := range g.writes {
		if _, err := w.WriteAt(s.bytes, s.at); err != nil {
			return fmt.Errorf("%w: write label: %w", ErrDisklabel, err)
		}
	}
	return nil
}

// PlanGrowVariant validates the growth of the last partition to the end of
// the area, without writing anything. area is the MBR partition after it was
// enlarged; others is as for [ReadVariant]. No partition is moved and nothing
// is shrunk. The last partition must be of type 4.2BSD and inside the area.
//
// The recorded size follows: the area for FreeBSD, with 'c'; the disk for
// NetBSD, with the whole disk partition, and on x86 'c' too.
//
// Copies of a NetBSD label that differ only in what growing rewrites are
// accepted, so that a plan applied to some of them can be run again. This
// relies on a sector being written whole or not at all: a copy that would need
// two sector writes is refused with [ErrNotAtomic].
func PlanGrowVariant(r io.ReaderAt, v Variant, area Area, others ...uint64) (BSDGrowth, error) {
	if err := v.validate(area); err != nil {
		return BSDGrowth{}, err
	}
	copies, err := v.find(r, area.Start, others)
	if err != nil {
		return BSDGrowth{}, err
	}
	var g BSDGrowth
	var grown []byte
	stale := copies[:0:0]
	for i, c := range copies {
		plan, b, err := v.grow(c.bytes, area)
		if err != nil {
			return BSDGrowth{}, err
		}
		if i == 0 {
			g, grown = plan, b
		} else if !bytes.Equal(b, grown) {
			return BSDGrowth{}, fmt.Errorf("%w: at bytes %d and %d", ErrDisagree, copies[0].pos, c.pos)
		}
		if !bytes.Equal(b, c.bytes) {
			stale = append(stale, c)
			// Report the growth of a copy that still has to be written.
			g = plan
		}
	}
	// Two copies may share a sector: each sector is read and written once.
	written := map[uint64]int{}
	for _, c := range stale {
		sector, err := changedSector(c, grown)
		if err != nil {
			return BSDGrowth{}, err
		}
		j, ok := written[sector]
		if !ok {
			b := make([]byte, SectorSize)
			if err := readSectors(r, sector, b); err != nil {
				return BSDGrowth{}, err
			}
			j = len(g.writes)
			written[sector] = j
			g.writes = append(g.writes, sectorWrite{int64(sector * SectorSize), b})
		}
		overlay(g.writes[j].bytes, g.writes[j].at, grown, int64(c.pos))
	}
	g.planned = true
	return g, nil
}

// changedSector returns the one sector in which grown differs from the copy c,
// which it does somewhere.
func changedSector(c labelAt, grown []byte) (uint64, error) {
	var first, last uint64
	found := false
	for i, b := range grown {
		if b == c.bytes[i] {
			continue
		}
		last = (c.pos + uint64(i)) / SectorSize
		if !found {
			first, found = last, true
		}
	}
	if first != last {
		return 0, fmt.Errorf("%w: at byte %d", ErrNotAtomic, c.pos)
	}
	return first, nil
}

// overlay copies into dst, which is at dstAt on the disk, the part of src, at
// srcAt, that they have in common.
func overlay(dst []byte, dstAt int64, src []byte, srcAt int64) {
	if d := srcAt - dstAt; d >= 0 && d < int64(len(dst)) {
		copy(dst[d:], src)
	} else if d < 0 && -d < int64(len(src)) {
		copy(dst, src[-d:])
	}
}

// grow returns one copy of the label as it must become.
func (v Variant) grow(old []byte, area Area) (BSDGrowth, []byte, error) {
	// The current partitions are judged against the area as it now is: a
	// partition beyond it would have to be shrunk.
	l, err := v.decode(old, area.Start, area.Sectors)
	if err != nil {
		return BSDGrowth{}, nil, err
	}
	index, end := -1, uint64(0)
	for i, p := range l.Partitions {
		if v.inner(i) && p.Size != 0 && p.End() > end {
			index, end = i, p.End()
		}
	}
	if index < 0 {
		return BSDGrowth{}, nil, ErrNoPartition
	}
	p := l.Partitions[index]
	if p.FSType != FSBSDFFS {
		return BSDGrowth{}, nil, fmt.Errorf("%w: partition %c has type %d", ErrNotFFS, Name(index), p.FSType)
	}
	areaEnd := area.Start + area.Sectors
	if p.Offset < area.Start || p.End() > areaEnd {
		return BSDGrowth{}, nil, fmt.Errorf("%w: partition %c [%d,%d) outside [%d,%d)",
			ErrOutsideSlice, Name(index), p.Offset, p.End(), area.Start, areaEnd)
	}

	le := binary.LittleEndian
	b := bytes.Clone(old)
	putSize := func(i int, size uint64) error {
		e := b[entriesOff+i*entrySize:]
		if was := uint64(le.Uint32(e)); was > size {
			return fmt.Errorf("%w: partition %c of %d sectors would become %d",
				ErrShrink, Name(i), was, size)
		}
		le.PutUint32(e, uint32(size))
		return nil
	}
	total := area.DiskSectors
	if v == FreeBSD {
		total = area.Sectors
	}
	if l.Sectors > total {
		return BSDGrowth{}, nil, fmt.Errorf("%w: label of %d sectors would become %d", ErrShrink, l.Sectors, total)
	}
	le.PutUint32(b[offSecPerUnit:], uint32(total))
	if err := putSize(v.raw(), total); err != nil {
		return BSDGrowth{}, nil, err
	}
	// On x86 'c' is the NetBSD area, or, in the images NetBSD ships, the whole
	// disk.
	if v == NetBSD {
		c := l.Partitions[RawPartition]
		switch {
		case c.Size == 0:
		case c.Offset == 0:
			err = putSize(RawPartition, total)
		case c.Offset == area.Start:
			err = putSize(RawPartition, area.Sectors)
		default:
			err = fmt.Errorf("%w: partition c starts at sector %d", ErrMalformed, c.Offset)
		}
		if err != nil {
			return BSDGrowth{}, nil, err
		}
	}
	g := BSDGrowth{Index: index, Offset: p.Offset, OldSize: p.Size, NewSize: areaEnd - p.Offset}
	// The partition ends inside the area, so this never shrinks it.
	le.PutUint32(b[entriesOff+index*entrySize:], uint32(g.NewSize))
	le.PutUint16(b[offChecksum:], 0)
	le.PutUint16(b[offChecksum:], checksum(b))
	return g, b, nil
}
