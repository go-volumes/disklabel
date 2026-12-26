//go:build openbsd

package disklabel

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// -vnd runs the test below, which needs root and takes the vnd0 device.
var vndFlag = flag.Bool("vnd", false, "run the vnd(4) test against disklabel(8), fdisk(8) and growfs(8)")

const (
	mib        = 1 << 20
	aSize      = 131072
	entryStart = 446
)

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	t.Logf("$ %s %s\n%s", name, strings.Join(args, " "), out)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(out)
}

// openBSDEntry returns the MBR slot of type A6 with its start and size.
func openBSDEntry(t *testing.T, f *os.File) (sector []byte, slot int, start, size uint64) {
	t.Helper()
	sector = make([]byte, SectorSize)
	if _, err := f.ReadAt(sector, 0); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		e := sector[entryStart+i*16:]
		if e[4] == 0xA6 {
			return sector, i, uint64(binary.LittleEndian.Uint32(e[8:])), uint64(binary.LittleEndian.Uint32(e[12:]))
		}
	}
	t.Fatal("fdisk made no A6 partition")
	return nil, 0, 0, 0
}

// theirs parses what disklabel(8) prints.
type theirs struct {
	fields     map[string]string
	partitions map[byte][]string // size, offset, type, ...
	text       string
}

func readTheirs(t *testing.T, args ...string) theirs {
	t.Helper()
	r := theirs{fields: map[string]string{}, partitions: map[byte][]string{}, text: run(t, "disklabel", args...)}
	for _, line := range strings.Split(r.text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(key, "  ") {
			r.partitions[key[2]] = strings.Fields(value)
		} else if f := strings.Fields(value); len(f) > 0 {
			r.fields[key] = f[0]
		}
	}
	return r
}

// agree checks the library's reading against disklabel(8)'s.
func agree(t *testing.T, l Label, r theirs) {
	t.Helper()
	for key, want := range map[string]uint64{
		"total sectors": l.Sectors, "boundstart": l.BoundStart, "boundend": l.BoundEnd,
	} {
		if r.fields[key] != strconv.FormatUint(want, 10) {
			t.Errorf("%s: disklabel(8) says %q, library %d", key, r.fields[key], want)
		}
	}
	if duid := fmt.Sprintf("%x", l.UID); r.fields["duid"] != duid {
		t.Errorf("duid: disklabel(8) says %s, library %s", r.fields["duid"], duid)
	}
	for i, p := range l.Partitions {
		f, listed := r.partitions[Name(i)]
		if listed != (p.Size != 0) {
			t.Errorf("%c: listed by disklabel(8) %v, library size %d", Name(i), listed, p.Size)
			continue
		}
		if listed && (f[0] != strconv.FormatUint(p.Size, 10) || f[1] != strconv.FormatUint(p.Offset, 10)) {
			t.Errorf("%c: disklabel(8) says %v, library %+v", Name(i), f, p)
		}
	}
}

// vnd attaches img to vnd0.
func vnd(t *testing.T, img string) *os.File {
	t.Helper()
	run(t, "vnconfig", "vnd0", img)
	f, err := os.OpenFile("/dev/rvnd0c", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// label writes a partition table with disklabel(8): 'a' at the start of the
// OpenBSD area, and 'd' of type last up to its end.
func label(t *testing.T, last string, start, end uint64) {
	t.Helper()
	var proto strings.Builder
	for _, line := range strings.Split(readTheirs(t, "vnd0").text, "\n") {
		// Keep the header and 'c'; the other partitions are ours.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "  c:") {
			continue
		}
		proto.WriteString(line + "\n")
	}
	fmt.Fprintf(&proto, "  a: %d %d 4.2BSD 2048 16384 1\n", aSize, start)
	fmt.Fprintf(&proto, "  d: %d %d %s\n", end-start-aSize, start+aSize, last)
	path := filepath.Join(t.TempDir(), "proto")
	if err := os.WriteFile(path, []byte(proto.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, "disklabel", "-R", "vnd0", path)
}

// disk makes a 256 MiB image with an fdisk(8) MBR and returns it attached.
func disk(t *testing.T, dir, last string) (img string, dev *os.File) {
	t.Helper()
	img = filepath.Join(dir, "disk.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 256*mib); err != nil {
		t.Fatal(err)
	}
	// Registered before the device is opened, so that it runs after the
	// close that vnd registers: a detach under an open device fails.
	t.Cleanup(func() {
		for _, c := range [][]string{{"umount", "/dev/vnd0d"}, {"umount", "/dev/vnd0a"}, {"vnconfig", "-u", "vnd0"}} {
			_ = exec.Command(c[0], c[1:]...).Run() // already undone on success
		}
	})
	dev = vnd(t, img)
	run(t, "fdisk", "-iy", "vnd0")
	// Where fdisk(8) puts the area is its choice.
	_, _, start, size := openBSDEntry(t, dev)
	label(t, last, start, start+size)
	return img, dev
}

// enlarge extends the image to 512 MiB and the A6 entry with it, as a
// partition table library would.
func enlarge(t *testing.T, img string, dev *os.File) (*os.File, Area) {
	t.Helper()
	dev.Close()
	run(t, "vnconfig", "-u", "vnd0")
	if err := os.Truncate(img, 512*mib); err != nil {
		t.Fatal(err)
	}
	dev = vnd(t, img)
	sector, slot, start, _ := openBSDEntry(t, dev)
	a := Area{Start: start, Sectors: 512*mib/SectorSize - start, DiskSectors: 512 * mib / SectorSize}
	binary.LittleEndian.PutUint32(sector[entryStart+slot*16+12:], uint32(a.Sectors))
	if _, err := dev.WriteAt(sector, 0); err != nil {
		t.Fatal(err)
	}
	return dev, a
}

func fsck(t *testing.T, device string) {
	t.Helper()
	// -n answers no to every question, so a question is a damaged filesystem.
	if out := run(t, "fsck_ffs", "-f", "-n", device); strings.Contains(out, "?") {
		t.Fatalf("%s is not clean", device)
	}
}

func TestVnd(t *testing.T) {
	if !*vndFlag {
		t.Skip("needs -vnd, root and a free vnd0")
	}
	t.Run("grow", func(t *testing.T) {
		dir := t.TempDir()
		img, dev := disk(t, dir, "4.2BSD 2048 16384 1")
		_, _, start, size := openBSDEntry(t, dev)

		// Read what disklabel(8) wrote.
		before, err := Read(dev, start)
		if err != nil {
			t.Fatal(err)
		}
		agree(t, before, readTheirs(t, "vnd0"))
		if before.BoundEnd != start+size {
			t.Fatalf("bound end %d, MBR end %d", before.BoundEnd, start+size)
		}

		mnt := t.TempDir()
		content := make([]byte, 4*mib)
		if _, err := rand.Read(content); err != nil {
			t.Fatal(err)
		}
		run(t, "newfs", "vnd0a")
		run(t, "newfs", "vnd0d")
		run(t, "mount", "/dev/vnd0d", mnt)
		if err := os.WriteFile(filepath.Join(mnt, "file"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		run(t, "umount", mnt)

		dev, area := enlarge(t, img, dev)
		defer dev.Close()
		// As on a live system disk: another partition stays mounted, so
		// the kernel keeps its in-core label.
		other := t.TempDir()
		run(t, "mount", "/dev/vnd0a", other)

		g, err := PlanGrow(dev, area)
		if err != nil {
			t.Fatal(err)
		}
		if g.Index != 3 || !g.Changed() {
			t.Fatalf("plan %+v", g)
		}
		if err := g.Apply(dev); err != nil {
			t.Fatal(err)
		}
		// Make the kernel read the label again, then compare.
		after := readTheirs(t, "-c", "vnd0")
		l, err := Read(dev, start)
		if err != nil {
			t.Fatal(err)
		}
		agree(t, l, after)
		if l.UID != before.UID || l.BoundEnd != area.Start+area.Sectors ||
			l.Partitions[3].Size != g.NewSize || l.Partitions[3].Offset != before.Partitions[3].Offset {
			t.Fatalf("after growth: %+v", l)
		}
		run(t, "fdisk", "vnd0")

		run(t, "growfs", "-y", "/dev/rvnd0d")
		// growfs(8) writes the primary superblock with fs_clean = 0, and the
		// kernel will not mount it read-write until fsck(8) has marked it clean.
		run(t, "fsck_ffs", "-f", "-p", "/dev/rvnd0d")
		fsck(t, "/dev/rvnd0d")
		run(t, "mount", "/dev/vnd0d", mnt)
		got, err := os.ReadFile(filepath.Join(mnt, "file"))
		if err != nil || !bytes.Equal(got, content) {
			t.Fatal("content changed", err)
		}
		df := run(t, "df", "-k", mnt)
		lines := strings.Fields(strings.Split(df, "\n")[1])
		if kib, err := strconv.Atoi(lines[1]); err != nil || kib < 350*1024 {
			t.Fatalf("filesystem of %s KiB did not grow", lines[1])
		}
		run(t, "umount", mnt)
		run(t, "umount", other)

		// growfs(8) rewrote the label through the kernel: still ours to read,
		// and nothing left to do.
		l, err = Read(dev, start)
		if err != nil {
			t.Fatal(err)
		}
		agree(t, l, readTheirs(t, "vnd0"))
		again, err := PlanGrow(dev, area)
		if err != nil || again.Changed() {
			t.Fatalf("second plan %+v, %v", again, err)
		}
		dev.Close()
		run(t, "vnconfig", "-u", "vnd0")
	})

	t.Run("swap last is refused", func(t *testing.T) {
		img, dev := disk(t, t.TempDir(), "swap")
		dev, area := enlarge(t, img, dev)
		defer dev.Close()
		want := make([]byte, 128*SectorSize)
		if _, err := dev.ReadAt(want, 0); err != nil {
			t.Fatal(err)
		}
		g, err := PlanGrow(dev, area)
		if !errors.Is(err, ErrNotFFS) || g.Changed() {
			t.Fatalf("%+v, %v", g, err)
		}
		got := make([]byte, len(want))
		if _, err := dev.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
			t.Fatal("a refusal wrote", err)
		}
	})
}
