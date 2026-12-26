//go:build freebsd

package disklabel

import (
	"os/exec"
	"strings"
	"testing"
)

// attach makes a memory disk of img and returns its name.
func attach(t *testing.T, img string) string {
	t.Helper()
	md := strings.TrimSpace(run(t, "mdconfig", "-a", "-t", "vnode", "-f", img))
	t.Cleanup(func() { _ = exec.Command("mdconfig", "-d", "-u", md).Run() }) // already undone on success
	return md
}

func detach(t *testing.T, md string) {
	t.Helper()
	run(t, "mdconfig", "-d", "-u", md)
}

// A legacy MBR install: slice 1 of type 0xA5 holds a disklabel written by
// gpart(8), with 'a' and, last, 'd'.
func TestFreeBSD(t *testing.T) {
	needVM(t)
	img := diskFile(t)
	md := attach(t, img)
	s1 := md + "s1"
	run(t, "gpart", "create", "-s", "mbr", md)
	run(t, "gpart", "add", "-t", "freebsd", md)
	run(t, "gpart", "create", "-s", "bsd", s1)
	run(t, "gpart", "add", "-t", "freebsd-ufs", "-i", "1", "-s", "64m", s1)
	run(t, "gpart", "add", "-t", "freebsd-ufs", "-i", "4", s1)
	want := content(t)
	for _, p := range []string{"a", "d"} {
		run(t, "newfs", "/dev/"+s1+p)
		writeFile(t, "/dev/"+s1+p, want)
	}
	old := run(t, "bsdlabel", s1)
	detach(t, md)

	a := enlarge(t, img, 0xA5)
	before := readImage(t, img, FreeBSD, Area{Start: a.Start, Sectors: a.Sectors, DiskSectors: a.DiskSectors})
	agree(t, before, old, a.Start)

	g := growImage(t, img, FreeBSD, a)
	if g.Index != 3 || g.Offset+g.NewSize != a.Start+a.Sectors {
		t.Fatalf("plan %+v", g)
	}

	md = attach(t, img)
	s1 = md + "s1"
	for _, what := range []string{md, s1} {
		if out := run(t, "gpart", "show", what); strings.Contains(out, "CORRUPT") {
			t.Fatal("gpart(8) wants a repair")
		}
	}
	if out := run(t, "gpart", "list", s1); !strings.Contains(out, "state: OK") {
		t.Fatal("state is not OK")
	}
	after := readImage(t, img, FreeBSD, a)
	agree(t, after, run(t, "bsdlabel", s1), a.Start)
	if after.Sectors != a.Sectors || after.Partitions[2].Size != a.Sectors ||
		after.Partitions[0] != before.Partitions[0] || after.Partitions[3].Size != g.NewSize {
		t.Fatalf("after growth: %+v", after)
	}
	checkFile(t, "/dev/"+s1+"a", want)
	checkFile(t, "/dev/"+s1+"d", want)
	run(t, "growfs", "-y", "/dev/"+s1+"d")
	fsck(t, "/dev/"+s1+"d")
	if kib := checkFile(t, "/dev/"+s1+"d", want); kib < 350*1024 {
		t.Fatalf("filesystem of %d KiB did not grow", kib)
	}
	detach(t, md)
	t.Log("PASS-ORACLE freebsd mbr+bsdlabel: gpart show OK, bsdlabel agrees, data kept, growfs and fsck clean")
}
