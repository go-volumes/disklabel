package disklabel

import (
	"encoding/binary"
	"fmt"
	"io"
)

// Area is the disk as it is after the MBR partition of the OpenBSD area has
// been enlarged.
type Area struct {
	// Start is the first sector of the OpenBSD MBR partition, which never moves.
	Start uint64
	// Sectors is its size, after growth.
	Sectors uint64
	// DiskSectors is the size of the whole disk.
	DiskSectors uint64
}

// Growth is a validated enlargement of the last partition, made by [PlanGrow]
// and applied by [Growth.Apply].
type Growth struct {
	// Index is the slot of the partition being grown.
	Index int
	// Offset is its first sector. It never changes.
	Offset uint64
	// OldSize and NewSize are its size before and after, in sectors.
	OldSize, NewSize uint64
	// OldBoundEnd and NewBoundEnd are the end of the OpenBSD area.
	OldBoundEnd, NewBoundEnd uint64

	at     int64
	sector [SectorSize]byte // the label sector as it must be written
}

// Changed reports whether [Growth.Apply] has anything to write.
func (g Growth) Changed() bool {
	return g.NewSize != g.OldSize || g.NewBoundEnd != g.OldBoundEnd
}

// Apply writes the label sector, as one aligned write of [SectorSize] bytes.
// Only the disk size, the end bound, the sizes of 'c' and of the grown
// partition and the checksum differ from the sector [PlanGrow] read. It writes
// nothing when the plan changes nothing. A value that [PlanGrow] did not return
// (the zero Growth, one built by hand, one decoded from a serialised form)
// carries no label and is refused with [ErrUnplanned].
//
// A raw disk refuses to be opened for writing (EPERM) at securelevel 2.
//
// The caller is responsible for the label not having changed since the plan
// was made, for syncing w, and for making the running kernel read it again
// (DIOCRLDINFO, or "disklabel -c").
func (g Growth) Apply(w io.WriterAt) error {
	if binary.LittleEndian.Uint32(g.sector[offMagic:]) != magic {
		return ErrUnplanned
	}
	if !g.Changed() {
		return nil
	}
	if _, err := w.WriteAt(g.sector[:], g.at); err != nil {
		return fmt.Errorf("%w: write label: %w", ErrDisklabel, err)
	}
	return nil
}

// PlanGrow validates the growth of the last partition to the end of the area,
// without writing anything. No partition is moved and nothing is shrunk. The
// last partition must be of type 4.2BSD; a partition that already reaches the
// end of the area gives a plan that changes nothing.
//
// Whether that partition is mounted as root is not something a label says: the
// caller checks it.
func PlanGrow(r io.ReaderAt, a Area) (Growth, error) {
	// Ordered so that no sum can wrap around.
	if a.DiskSectors > MaxSectors || a.Start >= a.DiskSectors || a.Sectors > a.DiskSectors-a.Start {
		return Growth{}, fmt.Errorf("%w: area of %d sectors at %d, disk of %d",
			ErrBeyondDisk, a.Sectors, a.Start, a.DiskSectors)
	}
	end := a.Start + a.Sectors
	l, err := Read(r, a.Start)
	if err != nil {
		return Growth{}, err
	}
	if binary.LittleEndian.Uint32(l.sector[offFlags:])&flagExtracted != 0 {
		return Growth{}, ErrExtracted
	}
	// The kernel takes the bounds from the label, not from the MBR: a start
	// that differs means one of the two is not describing this area.
	if l.BoundStart != a.Start {
		return Growth{}, fmt.Errorf("%w: label starts at %d, area at %d", ErrBounds, l.BoundStart, a.Start)
	}
	if l.BoundEnd > end {
		return Growth{}, fmt.Errorf("%w: bound end %d, area end %d", ErrShrink, l.BoundEnd, end)
	}
	for i, p := range l.Partitions {
		if i != RawPartition && p.Size != 0 && p.End() > a.DiskSectors {
			return Growth{}, fmt.Errorf("%w: partition %c ends at %d, disk has %d",
				ErrBeyondDisk, Name(i), p.End(), a.DiskSectors)
		}
	}
	index, ok := l.Last()
	if !ok {
		return Growth{}, ErrNoPartition
	}
	p := l.Partitions[index]
	if p.FSType != FSBSDFFS {
		return Growth{}, fmt.Errorf("%w: partition %c has type %d", ErrNotFFS, Name(index), p.FSType)
	}
	// A last partition outside the area is foreign; it cannot grow into it.
	if p.Offset < a.Start || p.End() > l.BoundEnd {
		return Growth{}, fmt.Errorf("%w: partition %c [%d,%d) outside [%d,%d)",
			ErrBounds, Name(index), p.Offset, p.End(), l.BoundStart, l.BoundEnd)
	}

	g := Growth{
		Index:       index,
		Offset:      p.Offset,
		OldSize:     p.Size,
		NewSize:     end - p.Offset,
		OldBoundEnd: l.BoundEnd,
		NewBoundEnd: end,
		at:          int64(labelSector(a.Start) * SectorSize),
		sector:      l.sector,
	}
	if !g.Changed() {
		return g, nil
	}
	s := g.sector[:]
	le := binary.LittleEndian
	put := func(hiOff, loOff int, v uint64) {
		le.PutUint16(s[hiOff:], uint16(v>>32))
		le.PutUint32(s[loOff:], uint32(v))
	}
	putSize := func(i int, v uint64) {
		e := entriesOff + i*entrySize
		put(e+10, e, v)
	}
	// The disk size and 'c' are what the kernel itself would write.
	put(offSecPerUnitH, offSecPerUnit, a.DiskSectors)
	putSize(RawPartition, a.DiskSectors)
	put(offBoundEndH, offBoundEnd, g.NewBoundEnd)
	putSize(index, g.NewSize)
	le.PutUint16(s[offChecksum:], 0)
	le.PutUint16(s[offChecksum:], checksum(s[:entriesOff+l.NPartitions*entrySize]))
	return g, nil
}
