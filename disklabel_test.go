package disklabel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

const (
	start    = 64
	oldDisk  = 10000
	oldEnd   = 9000 // end of the OpenBSD area
	newDisk  = 30000
	newEnd   = 29000
	lastSlot = 3 // 'd'
)

var uid = [8]byte{1, 2, 3, 4, 5, 6, 7, 8}

// image is a disk holding one label, as bytes.
type image struct {
	data   []byte
	writes int
}

func (m *image) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(m.data).ReadAt(p, off)
}

func (m *image) WriteAt(p []byte, off int64) (int, error) {
	m.writes++
	return copy(m.data[off:], p), nil
}

func (m *image) label() []byte { return m.data[(start+1)*SectorSize : (start+2)*SectorSize] }

// fix recomputes the checksum, after a test has edited the label.
func (m *image) fix() {
	s := m.label()
	n := min(int(binary.LittleEndian.Uint16(s[offNPartitions:])), MaxPartitions)
	binary.LittleEndian.PutUint16(s[offChecksum:], 0)
	binary.LittleEndian.PutUint16(s[offChecksum:], checksum(s[:entriesOff+n*entrySize]))
}

func (m *image) set(slot int, p Partition) {
	e := m.label()[entriesOff+slot*entrySize:]
	le := binary.LittleEndian
	le.PutUint32(e[0:], uint32(p.Size))
	le.PutUint32(e[4:], uint32(p.Offset))
	le.PutUint16(e[8:], uint16(p.Offset>>32))
	le.PutUint16(e[10:], uint16(p.Size>>32))
	e[12] = p.FSType
}

// newImage is a disk with 'a' (FFS), 'b' (swap), 'c' and a last FFS 'd'.
// Every byte that is not part of the label is a recognisable pattern.
func newImage() *image {
	m := &image{data: bytes.Repeat([]byte{0x5A}, (start+4)*SectorSize)}
	s := m.label()
	clear(s[:entriesOff+MaxPartitions*entrySize])
	le := binary.LittleEndian
	le.PutUint32(s[offMagic:], magic)
	le.PutUint32(s[offMagic2:], magic)
	le.PutUint16(s[offVersion:], version)
	le.PutUint32(s[offSecSize:], SectorSize)
	le.PutUint32(s[offNSectors:], 63)
	le.PutUint32(s[offSecPerCyl:], 63*255)
	le.PutUint32(s[offSecPerUnit:], oldDisk)
	le.PutUint32(s[offBoundStart:], start)
	le.PutUint32(s[offBoundEnd:], oldEnd)
	le.PutUint16(s[offNPartitions:], MaxPartitions)
	copy(s[offUID:], uid[:])
	m.set(0, Partition{Offset: start, Size: 2000, FSType: FSBSDFFS})
	m.set(1, Partition{Offset: 2064, Size: 1000, FSType: FSSwap})
	m.set(RawPartition, Partition{Size: oldDisk})
	m.set(lastSlot, Partition{Offset: 3064, Size: oldEnd - 3064, FSType: FSBSDFFS})
	m.fix()
	return m
}

func grown() Area { return Area{Start: start, Sectors: newEnd - start, DiskSectors: newDisk} }

func TestRead(t *testing.T) {
	l, err := Read(newImage(), start)
	if err != nil {
		t.Fatal(err)
	}
	if l.Sectors != oldDisk || l.BoundStart != start || l.BoundEnd != oldEnd ||
		l.UID != uid || l.NPartitions != MaxPartitions {
		t.Fatalf("label %+v", l)
	}
	want := Partition{Offset: 2064, Size: 1000, FSType: FSSwap}
	if l.Partitions[1] != want || want.End() != 3064 {
		t.Fatalf("b = %+v", l.Partitions[1])
	}
	if i, ok := l.Last(); !ok || i != lastSlot || Name(i) != 'd' {
		t.Fatalf("last = %d %v", i, ok)
	}
}

func TestGrow(t *testing.T) {
	m := newImage()
	before := bytes.Clone(m.data)
	g, err := PlanGrow(m, grown())
	if err != nil {
		t.Fatal(err)
	}
	if !g.Changed() || g.Index != lastSlot || g.Offset != 3064 || g.OldSize != oldEnd-3064 ||
		g.NewSize != newEnd-3064 || g.OldBoundEnd != oldEnd || g.NewBoundEnd != newEnd {
		t.Fatalf("plan %+v", g)
	}
	if m.writes != 0 || !bytes.Equal(before, m.data) {
		t.Fatal("planning wrote")
	}
	if err := g.Apply(m); err != nil {
		t.Fatal(err)
	}
	l, err := Read(m, start)
	if err != nil {
		t.Fatal(err)
	}
	if l.Sectors != newDisk || l.BoundEnd != newEnd || l.BoundStart != start || l.UID != uid {
		t.Fatalf("label %+v", l)
	}
	if l.Partitions[RawPartition] != (Partition{Size: newDisk}) ||
		l.Partitions[lastSlot] != (Partition{Offset: 3064, Size: newEnd - 3064, FSType: FSBSDFFS}) {
		t.Fatalf("partitions %+v", l.Partitions)
	}
	onlyChanged(t, before, m.data, lastSlot)

	// A second run has nothing to do, and does not write.
	again, err := PlanGrow(m, grown())
	if err != nil || again.Changed() {
		t.Fatalf("second plan %+v, %v", again, err)
	}
	if err := again.Apply(m); err != nil || m.writes != 1 {
		t.Fatalf("%v, %d writes", err, m.writes)
	}
}

// onlyChanged checks that before and after differ only in the fields a growth
// of the given slot is allowed to touch.
func onlyChanged(t *testing.T, before, after []byte, slot int) {
	t.Helper()
	label := (start + 1) * SectorSize
	allowed := map[int]bool{}
	allow := func(off, n int) {
		for i := range n {
			allowed[label+off+i] = true
		}
	}
	allow(offSecPerUnit, 4)
	allow(offSecPerUnitH, 2)
	allow(offBoundEnd, 4)
	allow(offBoundEndH, 2)
	allow(offChecksum, 2)
	for _, i := range []int{RawPartition, slot} {
		allow(entriesOff+i*entrySize, 4)
		allow(entriesOff+i*entrySize+10, 2)
	}
	for i := range before {
		if before[i] != after[i] && !allowed[i] {
			t.Errorf("byte %d changed: %#02x to %#02x", i, before[i], after[i])
		}
	}
}

// Sizes and bounds above 32 bits keep their high halves.
func TestGrow48Bits(t *testing.T) {
	m := newImage()
	const disk = 1<<40 + 12345
	g, err := PlanGrow(m, Area{Start: start, Sectors: disk - start, DiskSectors: disk})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(m); err != nil {
		t.Fatal(err)
	}
	l, err := Read(m, start)
	if err != nil {
		t.Fatal(err)
	}
	if l.Sectors != disk || l.BoundEnd != disk || l.Partitions[RawPartition].Size != disk ||
		l.Partitions[lastSlot].Size != disk-3064 {
		t.Fatalf("label %+v", l)
	}
	// The high half of an offset is read too.
	m.set(4, Partition{Offset: 1 << 41, Size: 1 << 33, FSType: FSBSDFFS})
	m.fix()
	l, err = Read(m, start)
	if err != nil || l.Partitions[4] != (Partition{Offset: 1 << 41, Size: 1 << 33, FSType: FSBSDFFS}) {
		t.Fatalf("e = %+v, %v", l.Partitions[4], err)
	}
}

// A plan that changes nothing carries the label exactly as read, even when the
// disk has grown past the sector count the label records.
func TestUnchangedPlanKeepsTheSector(t *testing.T) {
	m := newImage()
	g, err := PlanGrow(m, Area{Start: start, Sectors: oldEnd - start, DiskSectors: newDisk})
	if err != nil || g.Changed() {
		t.Fatal(g, err)
	}
	if !bytes.Equal(g.sector[:], m.label()) {
		t.Fatal("an unchanged plan rewrote its sector")
	}
}

// The bounds alone lagging behind still needs a write.
func TestGrowBoundsOnly(t *testing.T) {
	m := newImage()
	m.set(lastSlot, Partition{Offset: 3064, Size: newEnd - 3064, FSType: FSBSDFFS})
	m.fix()
	// The partition is already past the bound: ambiguous, refused.
	if _, err := PlanGrow(m, grown()); !errors.Is(err, ErrBounds) {
		t.Fatal(err)
	}
	m = newImage()
	m.set(lastSlot, Partition{Offset: 3064, Size: 100, FSType: FSBSDFFS})
	m.fix()
	g, err := PlanGrow(m, Area{Start: start, Sectors: 3164 - start, DiskSectors: oldDisk})
	if !errors.Is(err, ErrShrink) {
		t.Fatal(g, err)
	}
	g, err = PlanGrow(m, Area{Start: start, Sectors: oldEnd - start, DiskSectors: oldDisk})
	if err != nil || !g.Changed() || g.NewBoundEnd != g.OldBoundEnd || g.NewSize != oldEnd-3064 {
		t.Fatalf("%+v, %v", g, err)
	}
}

func TestRefusals(t *testing.T) {
	le := binary.LittleEndian
	d := func(p Partition) func(*image) {
		return func(m *image) { m.set(lastSlot, p); m.fix() }
	}
	u16 := func(off int, v uint16) func(*image) {
		return func(m *image) { le.PutUint16(m.label()[off:], v); m.fix() }
	}
	u32 := func(off int, v uint32) func(*image) {
		return func(m *image) { le.PutUint32(m.label()[off:], v); m.fix() }
	}
	for _, c := range []struct {
		name string
		edit func(*image)
		area Area
		want error
	}{
		{name: "no magic", edit: u32(offMagic, 0), want: ErrNoLabel},
		{name: "no second magic", edit: u32(offMagic2, 0), want: ErrNoLabel},
		{name: "big endian", edit: func(m *image) {
			binary.BigEndian.PutUint32(m.label()[offMagic:], magic)
			binary.BigEndian.PutUint32(m.label()[offMagic2:], magic)
		}, want: ErrByteOrder},
		{name: "two partitions", edit: u16(offNPartitions, 2), want: ErrMalformed},
		{name: "17 partitions", edit: u16(offNPartitions, 17), want: ErrMalformed},
		{name: "65535 partitions", edit: u16(offNPartitions, 65535), want: ErrMalformed},
		{name: "checksum", edit: func(m *image) { m.label()[offChecksum] ^= 1 }, want: ErrMalformed},
		{name: "version", edit: u16(offVersion, 0), want: ErrMalformed},
		{name: "4096-byte sectors", edit: u32(offSecSize, 4096), want: ErrSectorSize},
		{name: "no sectors per track", edit: u32(offNSectors, 0), want: ErrMalformed},
		{name: "no sectors per cylinder", edit: u32(offSecPerCyl, 0), want: ErrMalformed},
		{name: "bounds reversed", edit: u32(offBoundEnd, start-1), want: ErrMalformed},
		{name: "bound end over 47 bits", edit: u16(offBoundEndH, 0x8000), want: ErrMalformed},
		{name: "disk over 47 bits", edit: u16(offSecPerUnitH, 0x8000), want: ErrMalformed},
		{name: "partition over 47 bits",
			edit: d(Partition{Offset: MaxSectors, Size: 1, FSType: FSBSDFFS}), want: ErrMalformed},
		{name: "c not at 0", edit: func(m *image) {
			m.set(RawPartition, Partition{Offset: 1, Size: oldDisk})
			m.fix()
		}, want: ErrMalformed},
		{name: "overlap", edit: d(Partition{Offset: 3063, Size: 100, FSType: FSBSDFFS}), want: ErrOverlap},
		{name: "extracted label", edit: u32(offFlags, flagExtracted), want: ErrExtracted},
		{name: "another start", edit: u32(offBoundStart, start+1), want: ErrBounds},
		{name: "bounds beyond area", area: Area{Start: start, Sectors: 100, DiskSectors: newDisk}, want: ErrShrink},
		{name: "partition beyond disk",
			edit: d(Partition{Offset: newDisk, Size: 1, FSType: FSBSDFFS}), want: ErrBeyondDisk},
		{name: "empty", edit: func(m *image) {
			for _, i := range []int{0, 1, lastSlot} {
				m.set(i, Partition{})
			}
			m.fix()
		}, want: ErrNoPartition},
		{name: "swap last",
			edit: d(Partition{Offset: 3064, Size: oldEnd - 3064, FSType: FSSwap}), want: ErrNotFFS},
		{name: "unused type last",
			edit: d(Partition{Offset: 3064, Size: 1, FSType: FSUnused}), want: ErrNotFFS},
		{name: "last past the bound",
			edit: d(Partition{Offset: 3064, Size: oldEnd - 3063, FSType: FSBSDFFS}), want: ErrBounds},
		{name: "foreign last before the area", edit: func(m *image) {
			m.set(0, Partition{})
			m.set(1, Partition{})
			m.set(lastSlot, Partition{Offset: 1, Size: 10, FSType: FSBSDFFS})
			m.fix()
		}, want: ErrBounds},
		{name: "area over the disk", area: Area{Start: start, Sectors: newDisk, DiskSectors: newDisk}, want: ErrBeyondDisk},
		{name: "area start over the disk", area: Area{Start: newDisk, DiskSectors: newDisk}, want: ErrBeyondDisk},
		{name: "huge area", area: Area{Start: start, Sectors: ^uint64(0), DiskSectors: newDisk}, want: ErrBeyondDisk},
		{name: "huge disk", area: Area{Start: start, Sectors: 100, DiskSectors: MaxSectors + 1}, want: ErrBeyondDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newImage()
			if c.edit != nil {
				c.edit(m)
			}
			if c.area == (Area{}) {
				c.area = grown()
			}
			before := bytes.Clone(m.data)
			g, err := PlanGrow(m, c.area)
			if !errors.Is(err, c.want) || !errors.Is(err, ErrDisklabel) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			if g.Changed() {
				t.Fatal("a refused plan has something to write")
			}
			if err := g.Apply(m); !errors.Is(err, ErrUnplanned) || !bytes.Equal(before, m.data) {
				t.Fatal("a refusal wrote", err)
			}
		})
	}
}

// Writing the sector of a plan that has none would zero sector 0.
func TestApplyUnplanned(t *testing.T) {
	m := newImage()
	before := bytes.Clone(m.data)
	for _, g := range []Growth{{}, {OldSize: 10, NewSize: 20}} {
		if err := g.Apply(m); !errors.Is(err, ErrUnplanned) || !errors.Is(err, ErrDisklabel) {
			t.Fatal(err)
		}
	}
	if m.writes != 0 || !bytes.Equal(before, m.data) {
		t.Fatalf("%d writes", m.writes)
	}
}

// An unused slot may keep a stale offset far up the disk: it is not the last
// partition.
func TestUnusedSlotIsNotLast(t *testing.T) {
	m := newImage()
	m.set(4, Partition{Offset: newDisk - 1, FSType: FSSwap})
	m.fix()
	g, err := PlanGrow(m, grown())
	if err != nil || g.Index != lastSlot {
		t.Fatalf("%+v, %v", g, err)
	}
}

// With no MBR the label is at sector 1 and its area starts at 0.
func TestNoMBRBoundStart(t *testing.T) {
	m := &image{data: make([]byte, 4*SectorSize)}
	copy(m.data[SectorSize:], newImage().label())
	_, err := PlanGrow(m, Area{Sectors: newDisk, DiskSectors: newDisk})
	if !errors.Is(err, ErrBounds) {
		t.Fatal(err)
	}
}

func TestIOErrors(t *testing.T) {
	short := &image{data: make([]byte, SectorSize)}
	if _, err := Read(short, start); !errors.Is(err, ErrMalformed) || !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if _, err := Read(short, MaxSectors); !errors.Is(err, ErrBeyondDisk) {
		t.Fatal(err)
	}
	g, err := PlanGrow(newImage(), grown())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(failing{}); !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, ErrDisklabel) {
		t.Fatal(err)
	}
}

type failing struct{}

func (failing) WriteAt([]byte, int64) (int, error) { return 0, io.ErrClosedPipe }

// FuzzPlanGrow feeds any label sector and any area. Nothing may panic; an
// accepted plan must give a label that reads back, grows only, and a second
// plan that changes nothing.
func FuzzPlanGrow(f *testing.F) {
	f.Add(newImage().label(), uint64(newEnd-start), uint64(newDisk))
	f.Add(newImage().label(), uint64(oldEnd-start), uint64(oldDisk))
	f.Add([]byte{}, uint64(0), uint64(0))
	f.Fuzz(func(t *testing.T, sector []byte, sectors, disk uint64) {
		m := newImage()
		clear(m.label())
		copy(m.label(), sector)
		a := Area{Start: start, Sectors: sectors, DiskSectors: disk}
		// Twice: as given, and with a checksum that lets the parser through.
		for range 2 {
			before := bytes.Clone(m.data)
			g, err := PlanGrow(m, a)
			if err != nil {
				if !errors.Is(err, ErrDisklabel) {
					t.Fatal(err)
				}
				m.fix()
				continue
			}
			if g.NewSize < g.OldSize || g.NewBoundEnd < g.OldBoundEnd {
				t.Fatalf("shrinks: %+v", g)
			}
			if err := g.Apply(m); err != nil {
				t.Fatal(err)
			}
			onlyChanged(t, before, m.data, g.Index)
			again, err := PlanGrow(m, a)
			if err != nil || again.Changed() {
				t.Fatalf("after growth: %+v, %v", again, err)
			}
			return
		}
	})
}
