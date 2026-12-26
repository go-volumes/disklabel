//go:build freebsd || netbsd

package disklabel

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// -vm runs the tests against the system's own tools. They need root.
var vmFlag = flag.Bool("vm", false, "test against the system's disklabel tools (needs root)")

const (
	mib     = 1 << 20
	oldSize = 256 * mib
	newSize = 512 * mib
	mbrAt   = 446
)

func needVM(t *testing.T) {
	t.Helper()
	if !*vmFlag {
		t.Skip("needs -vm and root")
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	t.Logf("$ %s %s\n%s", name, strings.Join(args, " "), out)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(out)
}

func diskFile(t *testing.T) string {
	t.Helper()
	img := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, oldSize); err != nil {
		t.Fatal(err)
	}
	return img
}

// enlarge doubles the detached image, extends the MBR partition of type typ to
// its new end, as a partition table library would, and returns the area.
func enlarge(t *testing.T, img string, typ byte) Area {
	t.Helper()
	if err := os.Truncate(img, newSize); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sector := make([]byte, SectorSize)
	if _, err := f.ReadAt(sector, 0); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		e := sector[mbrAt+i*16:]
		if e[4] != typ {
			continue
		}
		start := uint64(binary.LittleEndian.Uint32(e[8:]))
		a := Area{Start: start, Sectors: newSize/SectorSize - start, DiskSectors: newSize / SectorSize}
		binary.LittleEndian.PutUint32(e[12:], uint32(a.Sectors))
		if _, err := f.WriteAt(sector, 0); err != nil {
			t.Fatal(err)
		}
		return a
	}
	t.Fatalf("no MBR partition of type %#x", typ)
	return Area{}
}

// growImage applies the library to the detached image.
func growImage(t *testing.T, img string, v Variant, a Area) BSDGrowth {
	t.Helper()
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	g, err := PlanGrowVariant(f, v, a)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Changed() || g.NewSize <= g.OldSize {
		t.Fatalf("plan %+v", g)
	}
	if err := g.Apply(f); err != nil {
		t.Fatal(err)
	}
	again, err := PlanGrowVariant(f, v, a)
	if err != nil || again.Changed() {
		t.Fatalf("second plan %v, %+v", err, again)
	}
	t.Logf("grown: %c at %d, %d -> %d sectors", Name(g.Index), g.Offset, g.OldSize, g.NewSize)
	return g
}

func readImage(t *testing.T, img string, v Variant, a Area) BSDLabel {
	t.Helper()
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l, err := ReadVariant(f, v, a)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

var partitionLine = regexp.MustCompile(`(?m)^\s*([a-t]):\s+(\d+)\s+(\d+)\s`)

// agree checks the library's reading against what the system's tool printed.
// base is what the tool subtracts from the offsets.
func agree(t *testing.T, l BSDLabel, out string, base uint64) {
	t.Helper()
	theirs := map[byte][2]uint64{}
	for _, m := range partitionLine.FindAllStringSubmatch(out, -1) {
		size, err1 := strconv.ParseUint(m[2], 10, 64)
		offset, err2 := strconv.ParseUint(m[3], 10, 64)
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		theirs[m[1][0]] = [2]uint64{size, offset}
	}
	for i, p := range l.Partitions {
		got, listed := theirs[Name(i)]
		if p.Size == 0 {
			if listed && got[0] != 0 {
				t.Errorf("%c: the system says %v, the library nothing", Name(i), got)
			}
			continue
		}
		if !listed || got != [2]uint64{p.Size, p.Offset - base} {
			t.Errorf("%c: the system says %v, the library %+v", Name(i), got, p)
		}
	}
	if len(theirs) == 0 {
		t.Fatal("no partition line")
	}
}

func content(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 4*mib)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// writeFile mounts device and puts want in a file there.
func writeFile(t *testing.T, device string, want []byte) {
	t.Helper()
	mnt := t.TempDir()
	run(t, "mount", device, mnt)
	defer run(t, "umount", mnt)
	if err := os.WriteFile(filepath.Join(mnt, "file"), want, 0o600); err != nil {
		t.Fatal(err)
	}
}

// checkFile mounts device, compares the file and returns the size in KiB.
func checkFile(t *testing.T, device string, want []byte) int {
	t.Helper()
	mnt := t.TempDir()
	run(t, "mount", device, mnt)
	defer run(t, "umount", mnt)
	got, err := os.ReadFile(filepath.Join(mnt, "file"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("content changed", err)
	}
	lines := strings.Split(strings.TrimSpace(run(t, "df", "-k", mnt)), "\n")
	kib, err := strconv.Atoi(strings.Fields(lines[len(lines)-1])[1])
	if err != nil {
		t.Fatal(err)
	}
	return kib
}

func fsck(t *testing.T, device string) {
	t.Helper()
	// -n answers no to every question, so a question is a damaged filesystem.
	if out := run(t, "fsck_ffs", "-f", "-n", device); strings.Contains(out, "?") {
		t.Fatalf("%s is not clean", device)
	}
}
