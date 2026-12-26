//go:build netbsd

package disklabel

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	netbsdStart = 2048
	aSize       = 131072
)

func attach(t *testing.T, img string) {
	t.Helper()
	run(t, "vnconfig", "vnd0", img)
}

func detach(t *testing.T) {
	t.Helper()
	run(t, "vnconfig", "-u", "vnd0")
}

var protoLine = regexp.MustCompile(`^\s*[a-p]:`)

// writeLabel replaces the partitions of vnd0's label with disklabel(8): 'a' at
// the start of the NetBSD area, 'e' up to its end, 'd' the disk and 'c' either
// the area or, as in the images NetBSD ships, the disk.
func writeLabel(t *testing.T, wholeC bool) {
	t.Helper()
	const total = oldSize / SectorSize
	var proto strings.Builder
	// The disk has no label yet: disklabel prints the one the kernel made up and
	// exits non-zero because that one has no boot or super block size. -R sets
	// both.
	made, err := exec.Command("disklabel", "vnd0").Output()
	if len(made) == 0 {
		t.Fatalf("disklabel vnd0: %v", err)
	}
	for _, line := range strings.Split(string(made), "\n") {
		if !protoLine.MatchString(line) {
			proto.WriteString(line + "\n")
		}
	}
	fmt.Fprintf(&proto, " a: %d %d 4.2BSD 1024 8192 16\n", aSize, netbsdStart)
	if wholeC {
		fmt.Fprintf(&proto, " c: %d 0 unused 0 0\n", total)
	} else {
		fmt.Fprintf(&proto, " c: %d %d unused 0 0\n", total-netbsdStart, netbsdStart)
	}
	fmt.Fprintf(&proto, " d: %d 0 unused 0 0\n", total)
	fmt.Fprintf(&proto, " e: %d %d 4.2BSD 1024 8192 16\n", total-netbsdStart-aSize, netbsdStart+aSize)
	path := filepath.Join(t.TempDir(), "proto")
	if err := os.WriteFile(path, []byte(proto.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, "disklabel", "-R", "vnd0", path)
}

// A NetBSD/amd64 layout: an MBR partition of type 0xA9 holding a disklabel.
func TestNetBSD(t *testing.T) {
	needVM(t)
	for _, wholeC := range []bool{false, true} {
		t.Run(fmt.Sprintf("wholeC=%v", wholeC), func(t *testing.T) {
			img := diskFile(t)
			t.Cleanup(func() { _ = exec.Command("vnconfig", "-u", "vnd0").Run() }) // already undone on success
			attach(t, img)
			run(t, "fdisk", "-f", "-i", "vnd0")
			run(t, "fdisk", "-f", "-u", "-0", "-s",
				"169/"+strconv.Itoa(netbsdStart)+"/"+strconv.Itoa(oldSize/SectorSize-netbsdStart), "vnd0")
			writeLabel(t, wholeC)
			want := content(t)
			for _, p := range []string{"a", "e"} {
				run(t, "newfs", "-O", "1", "/dev/rvnd0"+p)
				writeFile(t, "/dev/vnd0"+p, want)
			}
			old := run(t, "disklabel", "vnd0")
			detach(t)

			a := enlarge(t, img, 0xA9)
			// Before growth the disk partition ends at the old end.
			before := readImage(t, img, NetBSD, a)
			agree(t, before, old, 0)

			g := growImage(t, img, NetBSD, a)
			if g.Index != 4 || g.Offset+g.NewSize != a.Start+a.Sectors {
				t.Fatalf("plan %+v", g)
			}

			attach(t, img)
			run(t, "fdisk", "vnd0")
			out := run(t, "disklabel", "vnd0")
			after := readImage(t, img, NetBSD, a)
			// The kernel makes its 'c' the MBR partition whatever the label on
			// disk says (kern/subr_disk_mbr.c); the library reports the disk.
			kernel := after
			kernel.Partitions[2].Offset, kernel.Partitions[2].Size = a.Start, a.Sectors
			agree(t, kernel, out, 0)
			cSize := a.Sectors
			if wholeC {
				cSize = a.DiskSectors
			}
			if !strings.Contains(out, "total sectors: "+strconv.FormatUint(a.DiskSectors, 10)) ||
				after.Partitions[0] != before.Partitions[0] || after.Partitions[2].Size != cSize ||
				after.Partitions[3].Size != a.DiskSectors || after.Partitions[4].Size != g.NewSize {
				t.Fatalf("after growth: %+v", after)
			}
			checkFile(t, "/dev/vnd0a", want)
			checkFile(t, "/dev/vnd0e", want)
			run(t, "resize_ffs", "-y", "/dev/rvnd0e")
			fsck(t, "/dev/rvnd0e")
			if kib := checkFile(t, "/dev/vnd0e", want); kib < 350*1024 {
				t.Fatalf("filesystem of %d KiB did not grow", kib)
			}
			detach(t)
			t.Logf("PASS-ORACLE netbsd mbr+disklabel wholeC=%v: disklabel agrees, data kept, resize_ffs and fsck clean", wholeC)
		})
	}
}
