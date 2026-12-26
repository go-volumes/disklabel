package disklabel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

const (
	sliceStart = 64
	sliceOld   = 2000
	sliceNew   = 4000
	diskOld    = sliceStart + sliceOld
	diskNew    = sliceStart + sliceNew
)

func sliceArea() Area { return Area{Start: sliceStart, Sectors: sliceNew, DiskSectors: diskNew} }

// bsd describes a FreeBSD or NetBSD label to be written on a test disk.
type bsd struct {
	secperunit uint32
	n          int
	parts      map[int]Partition
}

func (d bsd) bytes() []byte {
	le := binary.LittleEndian
	b := make([]byte, entriesOff+d.n*entrySize)
	le.PutUint32(b[offMagic:], magic)
	le.PutUint32(b[offMagic2:], magic)
	le.PutUint32(b[offSecSize:], SectorSize)
	le.PutUint32(b[offSecPerUnit:], d.secperunit)
	le.PutUint16(b[offNPartitions:], uint16(d.n))
	for i, p := range d.parts {
		e := b[entriesOff+i*entrySize:]
		le.PutUint32(e[0:], uint32(p.Size))
		le.PutUint32(e[4:], uint32(p.Offset))
		// fsize, which OpenBSD would read as high bits.
		le.PutUint32(e[8:], 0x00020001)
		e[12] = p.FSType
	}
	return sign(b)
}

// sign sets the checksum of a label.
func sign(b []byte) []byte {
	binary.LittleEndian.PutUint16(b[offChecksum:], 0)
	binary.LittleEndian.PutUint16(b[offChecksum:], checksum(b))
	return b
}

// freebsd is a label with offsets counted from base.
func freebsd(base uint64) bsd {
	return bsd{secperunit: sliceOld, n: 8, parts: map[int]Partition{
		0: {Offset: base + 16, Size: 1000, FSType: FSBSDFFS},
		1: {Offset: base + 1016, Size: 100, FSType: FSSwap},
		2: {Offset: base, Size: sliceOld},
		3: {Offset: base + 1116, Size: sliceOld - 1116, FSType: FSBSDFFS},
	}}
}

// netbsd is an x86 label: 'c' is the NetBSD area and 'd' the disk.
func netbsd() bsd {
	return bsd{secperunit: diskOld, n: 8, parts: map[int]Partition{
		0: {Offset: sliceStart, Size: sliceOld, FSType: FSBSDFFS},
		2: {Offset: sliceStart, Size: sliceOld},
		3: {Size: diskOld},
	}}
}

// put writes b at byte off of a new disk, or of the one given.
func put(data []byte, off int, b []byte) []byte {
	if data == nil {
		data = bytes.Repeat([]byte{0x5A}, (sliceStart+128)*SectorSize)
		// No stray magic numbers in the sectors that are scanned.
		clear(data[:scanSectors*SectorSize])
	}
	copy(data[off:], b)
	return data
}

const labelByte = (sliceStart + 1) * SectorSize

func labelledDisk(d bsd) *image { return &image{data: put(nil, labelByte, d.bytes())} }

func TestVariantOf(t *testing.T) {
	for typ, want := range map[uint8]Variant{0xA5: FreeBSD, 0xA6: OpenBSD, 0xA9: NetBSD, 0x83: 0} {
		if v, ok := VariantOf(typ); v != want || ok != (want != 0) {
			t.Errorf("%#x: %d %v", typ, v, ok)
		}
	}
}

// Relative offsets (bsdlabel's) and absolute ones read the same, as in
// g_part_bsd.c.
func TestReadFreeBSD(t *testing.T) {
	for _, base := range []uint64{0, sliceStart, 5000} {
		l, err := ReadVariant(labelledDisk(freebsd(base)), FreeBSD, sliceArea())
		if err != nil {
			t.Fatal(base, err)
		}
		a := Partition{Offset: sliceStart + 16, Size: 1000, FSType: FSBSDFFS}
		if l.Variant != FreeBSD || l.Sectors != sliceOld || l.NPartitions != 8 ||
			l.Partitions[0] != a || l.Partitions[2].Offset != sliceStart || l.Partitions[4] != (Partition{}) {
			t.Fatal(base, l)
		}
	}
	// 20 slots are FreeBSD's limit.
	d := freebsd(0)
	d.n = MaxBSDPartitions
	d.parts[19] = Partition{Offset: 8, Size: 8, FSType: FSSwap}
	l, err := ReadVariant(labelledDisk(d), FreeBSD, sliceArea())
	if err != nil || l.Partitions[19].Offset != sliceStart+8 {
		t.Fatal(err, l)
	}
}

// onlyRewritten reports the slots whose size changed and fails on any other
// change than sizes, the disk size and the checksum.
func onlyRewritten(t *testing.T, before, after []byte, labelAt ...int) {
	t.Helper()
	got := bytes.Clone(after)
	for _, at := range labelAt {
		copy(got[at+offSecPerUnit:][:4], before[at+offSecPerUnit:])
		copy(got[at+offChecksum:][:2], before[at+offChecksum:])
		n := int(binary.LittleEndian.Uint16(before[at+offNPartitions:]))
		for i := range n {
			copy(got[at+entriesOff+i*entrySize:][:4], before[at+entriesOff+i*entrySize:])
		}
	}
	if !bytes.Equal(before, got) {
		t.Fatal("something else than the sizes changed")
	}
}

func apply(t *testing.T, m *image, v Variant, others ...uint64) BSDGrowth {
	t.Helper()
	g, err := PlanGrowVariant(m, v, sliceArea(), others...)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Changed() || m.writes != 0 {
		t.Fatal("plan", g)
	}
	if err := g.Apply(m); err != nil {
		t.Fatal(err)
	}
	again, err := PlanGrowVariant(m, v, sliceArea(), others...)
	if err != nil || again.Changed() || again.NewSize != g.NewSize || again.OldSize != g.NewSize {
		t.Fatal("second plan", err, again)
	}
	return g
}

func sizes(t *testing.T, m *image, v Variant, others ...uint64) (BSDLabel, [MaxBSDPartitions]uint64) {
	t.Helper()
	l, err := ReadVariant(m, v, sliceArea(), others...)
	if err != nil {
		t.Fatal(err)
	}
	var s [MaxBSDPartitions]uint64
	for i, p := range l.Partitions {
		s[i] = p.Size
	}
	return l, s
}

func TestGrowFreeBSD(t *testing.T) {
	for _, base := range []uint64{0, sliceStart} {
		m := labelledDisk(freebsd(base))
		before := bytes.Clone(m.data)
		g := apply(t, m, FreeBSD)
		if g.Index != 3 || g.Offset != sliceStart+1116 || g.OldSize != sliceOld-1116 || g.NewSize != sliceNew-1116 {
			t.Fatal(g)
		}
		onlyRewritten(t, before, m.data, labelByte)
		l, s := sizes(t, m, FreeBSD)
		if l.Sectors != sliceNew || s != [MaxBSDPartitions]uint64{1000, 100, sliceNew, sliceNew - 1116} {
			t.Fatal(l.Sectors, s)
		}
	}
}

func TestGrowNetBSD(t *testing.T) {
	wholeC := netbsd()
	wholeC.parts[2] = Partition{Size: diskOld}
	noC := netbsd()
	delete(noC.parts, 2)
	rawC := netbsd()
	rawC.n = 3
	rawC.parts = map[int]Partition{
		0: {Offset: sliceStart, Size: sliceOld, FSType: FSBSDFFS},
		2: {Size: diskOld},
	}
	for name, c := range map[string]struct {
		v    Variant
		d    bsd
		want [MaxBSDPartitions]uint64
	}{
		"c is the area": {NetBSD, netbsd(), [MaxBSDPartitions]uint64{sliceNew, 0, sliceNew, diskNew}},
		"c is the disk": {NetBSD, wholeC, [MaxBSDPartitions]uint64{sliceNew, 0, diskNew, diskNew}},
		"no c":          {NetBSD, noC, [MaxBSDPartitions]uint64{sliceNew, 0, 0, diskNew}},
		"raw c":         {NetBSDRawC, rawC, [MaxBSDPartitions]uint64{sliceNew, 0, diskNew}},
	} {
		m := labelledDisk(c.d)
		before := bytes.Clone(m.data)
		g := apply(t, m, c.v)
		if g.Index != 0 || g.Offset != sliceStart || g.OldSize != sliceOld || g.NewSize != sliceNew {
			t.Fatal(name, g)
		}
		onlyRewritten(t, before, m.data, labelByte)
		if l, s := sizes(t, m, c.v); l.Sectors != diskNew || s != c.want {
			t.Fatal(name, l.Sectors, s)
		}
	}
}

// copies is a NetBSD disk with a label everywhere the kernel may look: in the
// area, at the start of the disk, in a second NetBSD area, at odd offsets, two
// sharing a sector, and two across two sectors of which growth changes only one.
func copies() (*image, []int) {
	at := []int{
		labelByte,
		64,             // start of the disk
		SectorSize + 4, // start of the disk, second sector
		100*SectorSize + 16,
		// Shares its first sector; what crosses into the next does not change.
		100*SectorSize + 300,
		// Everything that changes is in the second sector.
		101*SectorSize + 472,
	}
	var data []byte
	for _, off := range at {
		data = put(data, off, netbsd().bytes())
	}
	return &image{data: data}, at
}

func TestGrowNetBSDCopies(t *testing.T) {
	m, at := copies()
	// The label at 64 ends at 64+276, before the one at 516.
	before := bytes.Clone(m.data)
	apply(t, m, NetBSD, 100)
	onlyRewritten(t, before, m.data, at...)
	want := m.data[labelByte:][:entriesOff+8*entrySize]
	for _, off := range at {
		if !bytes.Equal(m.data[off:][:len(want)], want) {
			t.Fatal("copy at", off, "was not written")
		}
	}
}

// A copy whose growth changes two sectors could be torn between two writes,
// with a checksum that is wrong from then on: refused before anything is
// written.
func TestNetBSDNotAtomic(t *testing.T) {
	// The boundary falls after the disk size, before the checksum.
	for _, off := range []int{SectorSize + 400, 100*SectorSize + 424} {
		m := &image{data: put(nil, off, netbsd().bytes())}
		if _, err := ReadVariant(m, NetBSD, sliceArea(), 100); err != nil {
			t.Fatal(off, err)
		}
		g, err := PlanGrowVariant(m, NetBSD, sliceArea(), 100)
		if !errors.Is(err, ErrNotAtomic) || !errors.Is(err, ErrDisklabel) || g.Changed() || m.writes != 0 {
			t.Fatal(off, err)
		}
	}
}

func TestVariantApplyUnplanned(t *testing.T) {
	m := labelledDisk(netbsd())
	before := bytes.Clone(m.data)
	for _, g := range []BSDGrowth{{}, {OldSize: 10, NewSize: 20}} {
		if err := g.Apply(m); !errors.Is(err, ErrUnplanned) || !errors.Is(err, ErrDisklabel) {
			t.Fatal(err)
		}
	}
	if m.writes != 0 || !bytes.Equal(before, m.data) {
		t.Fatal("wrote")
	}
}

func TestVariantOpenBSDLabel(t *testing.T) {
	for v, d := range map[Variant]bsd{FreeBSD: freebsd(0), NetBSD: netbsd(), NetBSDRawC: netbsd()} {
		b := d.bytes()
		binary.LittleEndian.PutUint16(b[offVersion:], version)
		m := &image{data: put(nil, labelByte, sign(b))}
		if _, err := ReadVariant(m, v, sliceArea()); !errors.Is(err, ErrVariant) {
			t.Error(v, err)
		}
		if _, err := PlanGrowVariant(m, v, sliceArea()); !errors.Is(err, ErrVariant) {
			t.Error(v, err)
		}
	}
}

// Relative offsets named NetBSD would be taken from the start of the disk.
func TestVariantRelativeAsNetBSD(t *testing.T) {
	m := labelledDisk(freebsd(0))
	if _, err := ReadVariant(m, NetBSDRawC, sliceArea()); !errors.Is(err, ErrVariant) {
		t.Fatal(err)
	}
	if _, err := PlanGrowVariant(m, NetBSDRawC, sliceArea()); !errors.Is(err, ErrVariant) {
		t.Fatal(err)
	}
	// An unused type is no filesystem: such a slot may cover anything.
	d := netbsd()
	d.parts[4] = Partition{Size: diskOld}
	d.parts[0] = Partition{Offset: sliceStart, Size: sliceOld, FSType: FSBSDFFS}
	if _, err := ReadVariant(labelledDisk(d), NetBSD, sliceArea()); errors.Is(err, ErrVariant) {
		t.Fatal(err)
	}
}

// A plan applied only in part can be planned and applied again.
func TestGrowNetBSDResume(t *testing.T) {
	full, _ := copies()
	g, err := PlanGrowVariant(full, NetBSD, sliceArea(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(full); err != nil {
		t.Fatal(err)
	}
	// One whole sector per write, two copies sharing one.
	if len(g.writes) != 5 {
		t.Fatal(len(g.writes))
	}
	for _, w := range g.writes {
		if len(w.bytes) != SectorSize || w.at%SectorSize != 0 {
			t.Fatal(w.at, len(w.bytes))
		}
	}
	for done := 1; done < len(g.writes); done++ {
		m, _ := copies()
		part := g
		part.writes = g.writes[:done]
		if err := part.Apply(m); err != nil {
			t.Fatal(err)
		}
		m.writes = 0
		if _, err := ReadVariant(m, NetBSD, sliceArea(), 100); !errors.Is(err, ErrDisagree) {
			t.Fatal(done, err)
		}
		if again := apply(t, m, NetBSD, 100); again.OldSize != sliceOld {
			t.Fatal(done, again)
		}
		if !bytes.Equal(m.data, full.data) {
			t.Fatal(done, "differs from one run")
		}
	}
}

func TestNetBSDDisagree(t *testing.T) {
	other := netbsd()
	other.parts[1] = Partition{Offset: sliceStart + 8, Size: 8, FSType: FSSwap}
	other.parts[0] = Partition{Offset: sliceStart + 16, Size: sliceOld - 16, FSType: FSBSDFFS}
	m := &image{data: put(put(nil, labelByte, netbsd().bytes()), 0, other.bytes())}
	if _, err := ReadVariant(m, NetBSD, sliceArea()); !errors.Is(err, ErrDisagree) {
		t.Fatal(err)
	}
	if _, err := PlanGrowVariant(m, NetBSD, sliceArea()); !errors.Is(err, ErrDisagree) {
		t.Fatal(err)
	}
}

type change func(d *bsd)

func set(slot int, p Partition) change { return func(d *bsd) { d.parts[slot] = p } }

func TestVariantRefusals(t *testing.T) {
	ffs := func(off, size uint64) Partition { return Partition{Offset: off, Size: size, FSType: FSBSDFFS} }
	// read: refused by reading too; otherwise only growth is.
	for name, c := range map[string]struct {
		v    Variant
		d    bsd
		f    change
		read bool
		want error
	}{
		"few slots":       {FreeBSD, freebsd(0), func(d *bsd) { d.n = 7 }, true, ErrMalformed},
		"many slots":      {FreeBSD, freebsd(0), func(d *bsd) { d.n = 21 }, true, ErrMalformed},
		"no raw slot":     {NetBSD, netbsd(), func(d *bsd) { d.n = 3; delete(d.parts, 3) }, true, ErrMalformed},
		"17 netbsd slots": {NetBSD, netbsd(), func(d *bsd) { d.n = 17 }, true, ErrMalformed},
		"below c":         {FreeBSD, freebsd(sliceStart), set(0, ffs(8, 8)), true, ErrOutsideSlice},
		// Its offset relative to c wraps around, and its end with it, back
		// inside the slice: only the comparison of the offsets sees it.
		"straddles c's start": {FreeBSD, freebsd(sliceStart), set(0, ffs(sliceStart-8, 16)), true, ErrOutsideSlice},
		"c unused":            {FreeBSD, freebsd(0), func(d *bsd) { delete(d.parts, 2) }, true, ErrMalformed},
		"beyond the slice":    {FreeBSD, freebsd(0), set(3, ffs(1116, sliceNew)), true, ErrOutsideSlice},
		"raw not at 0":        {NetBSD, netbsd(), set(3, Partition{Offset: 1, Size: diskOld - 1}), true, ErrMalformed},
		"raw unused":          {NetBSD, netbsd(), func(d *bsd) { delete(d.parts, 3) }, true, ErrMalformed},
		"overlap":             {FreeBSD, freebsd(0), set(1, ffs(1000, 100)), true, ErrOverlap},
		"nothing to grow":     {FreeBSD, freebsd(0), func(d *bsd) { d.parts = map[int]Partition{2: d.parts[2]} }, false, ErrNoPartition},
		"last is swap":        {FreeBSD, freebsd(0), set(3, Partition{Offset: 1116, Size: 8, FSType: FSSwap}), false, ErrNotFFS},
		"before the area":     {NetBSD, netbsd(), set(0, ffs(8, 40)), false, ErrOutsideSlice},
		"after the area":      {NetBSD, netbsd(), set(0, ffs(sliceStart, sliceNew+1)), false, ErrOutsideSlice},
		"label past the area": {FreeBSD, freebsd(0), func(d *bsd) { d.secperunit = sliceNew + 1 }, false, ErrShrink},
		"c longer than slice": {FreeBSD, freebsd(0), set(2, Partition{Size: sliceNew + 1}), true, ErrOutsideSlice},
		"raw past the disk":   {NetBSD, netbsd(), set(3, Partition{Size: diskNew + 1}), false, ErrShrink},
		"c past the area":     {NetBSD, netbsd(), set(2, Partition{Offset: sliceStart, Size: sliceNew + 1}), false, ErrShrink},
		"c elsewhere":         {NetBSD, netbsd(), set(2, Partition{Offset: 8, Size: 8}), false, ErrMalformed},
	} {
		c.f(&c.d)
		m := labelledDisk(c.d)
		before := bytes.Clone(m.data)
		g, err := PlanGrowVariant(m, c.v, sliceArea())
		if !errors.Is(err, c.want) || !errors.Is(err, ErrDisklabel) || g.Changed() {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := ReadVariant(m, c.v, sliceArea()); (c.read && !errors.Is(err, c.want)) || (!c.read && err != nil) {
			t.Errorf("%s: read: %v", name, err)
		}
		if err := g.Apply(m); !errors.Is(err, ErrUnplanned) || !bytes.Equal(before, m.data) {
			t.Errorf("%s: wrote", name)
		}
	}
}

func TestVariantSectorRefusals(t *testing.T) {
	for _, v := range []Variant{FreeBSD, NetBSD} {
		d := freebsd(0)
		if v == NetBSD {
			d = netbsd()
		}
		for name, c := range map[string]struct {
			f    func(b []byte)
			want error
		}{
			"no label": {func(b []byte) { b[offMagic2] = 0 }, ErrNoLabel},
			"big-endian": {func(b []byte) {
				binary.BigEndian.PutUint32(b[offMagic:], magic)
				binary.BigEndian.PutUint32(b[offMagic2:], magic)
			}, ErrByteOrder},
			"checksum":    {func(b []byte) { b[offSecPerUnit] ^= 1 }, ErrMalformed},
			"sector size": {func(b []byte) { b[offSecSize+1] = 0x10; sign(b) }, ErrSectorSize},
		} {
			b := d.bytes()
			c.f(b)
			m := &image{data: put(nil, labelByte, b)}
			if _, err := PlanGrowVariant(m, v, sliceArea()); !errors.Is(err, c.want) {
				t.Error(v, name, err)
			}
		}
	}
}

func TestVariantAreaRefusals(t *testing.T) {
	const big = 1 << 32
	m := labelledDisk(netbsd())
	for name, c := range map[string]struct {
		v      Variant
		a      Area
		others []uint64
		want   error
	}{
		"no variant":    {0, sliceArea(), nil, ErrVariant},
		"openbsd":       {OpenBSD, sliceArea(), nil, ErrVariant},
		"next variant":  {NetBSDRawC + 1, sliceArea(), nil, ErrVariant},
		"disk too big":  {NetBSD, Area{Start: sliceStart, Sectors: sliceNew, DiskSectors: big}, nil, ErrTooBig},
		"starts after":  {NetBSD, Area{Start: diskNew, DiskSectors: diskNew}, nil, ErrBeyondDisk},
		"ends after":    {NetBSD, Area{Start: sliceStart, Sectors: sliceNew + 1, DiskSectors: diskNew}, nil, ErrBeyondDisk},
		"wraps":         {NetBSD, Area{Start: sliceStart, Sectors: 1<<64 - 1, DiskSectors: diskNew}, nil, ErrBeyondDisk},
		"other too big": {NetBSD, sliceArea(), []uint64{big}, ErrTooBig},
		"unreadable":    {NetBSD, sliceArea(), []uint64{9000}, ErrMalformed},
		"no freebsd":    {FreeBSD, Area{Start: 1000, Sectors: 8, DiskSectors: 2000}, nil, ErrMalformed},
	} {
		if _, err := ReadVariant(m, c.v, c.a, c.others...); !errors.Is(err, c.want) {
			t.Error(name, err)
		}
		if _, err := PlanGrowVariant(m, c.v, c.a, c.others...); !errors.Is(err, c.want) {
			t.Error(name, err)
		}
	}
}

// failAfter fails every read after the first n.
type failAfter struct {
	r io.ReaderAt
	n int
}

func (f *failAfter) ReadAt(p []byte, off int64) (int, error) {
	if f.n--; f.n < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return f.r.ReadAt(p, off)
}

func TestVariantIOErrors(t *testing.T) {
	m, _ := copies()
	// Three areas are scanned, then each copy is read again to be written.
	for _, n := range []int{0, 3, 4} {
		if _, err := PlanGrowVariant(&failAfter{m, n}, NetBSD, sliceArea(), 100); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Error(n, err)
		}
	}
	g, err := PlanGrowVariant(m, NetBSD, sliceArea(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(failing{}); !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, ErrDisklabel) {
		t.Fatal(err)
	}
}

// Whatever the sector holds, reading and planning return an error of the
// package or a plan that only grows and leaves a label that reads back.
func FuzzPlanGrowVariant(f *testing.F) {
	f.Add(freebsd(0).bytes(), uint8(FreeBSD), uint32(sliceNew), uint32(diskNew))
	f.Add(freebsd(sliceStart).bytes(), uint8(FreeBSD), uint32(sliceOld), uint32(diskOld))
	f.Add(netbsd().bytes(), uint8(NetBSD), uint32(sliceNew), uint32(diskNew))
	f.Add(netbsd().bytes(), uint8(NetBSDRawC), uint32(sliceNew), uint32(diskNew))
	f.Add([]byte{}, uint8(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, label []byte, variant uint8, sectors, total uint32) {
		m := &image{data: put(nil, labelByte, label[:min(len(label), SectorSize)])}
		v := Variant(variant)
		a := Area{Start: sliceStart, Sectors: uint64(sectors), DiskSectors: uint64(total)}
		// Twice: as given, and with a checksum that lets the parser through.
		for range 2 {
			before := bytes.Clone(m.data)
			_, rerr := ReadVariant(m, v, a)
			if rerr != nil && !errors.Is(rerr, ErrDisklabel) {
				t.Fatal(rerr)
			}
			g, err := PlanGrowVariant(m, v, a)
			if err != nil {
				if !errors.Is(err, ErrDisklabel) {
					t.Fatal(err)
				}
				s := m.data[labelByte:][:SectorSize]
				n := min(int(binary.LittleEndian.Uint16(s[offNPartitions:])), MaxBSDPartitions)
				sign(s[:entriesOff+n*entrySize])
				continue
			}
			if g.NewSize < g.OldSize || g.Offset+g.NewSize != a.Start+a.Sectors {
				t.Fatal(g)
			}
			if err := g.Apply(m); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadVariant(m, v, a); err != nil {
				t.Fatal(err)
			}
			again, err := PlanGrowVariant(m, v, a)
			if err != nil || again.Changed() {
				t.Fatal(err, again)
			}
			onlyRewritten(t, before, m.data, labelByte)
			return
		}
	})
}
