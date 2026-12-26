# disklabel

Pure-Go (CGO=0) OpenBSD [disklabel(5)](https://man.openbsd.org/disklabel.5)
reader, validator and in-place grower. No OS calls: the disk is an
`io.ReaderAt` and an `io.WriterAt`.

It handles the label that OpenBSD/amd64 and /arm64 keep in an MBR partition of
type 0xA6. Finding and enlarging that MBR partition is the job of a partition
table library such as [go-volumes/gpt](https://github.com/go-volumes/gpt); this
package does not depend on one.

## Growing the last partition

```go
// start and sectors describe the A6 MBR partition as it is after growth,
// diskSectors the whole disk. All are 512-byte sectors.
g, err := disklabel.PlanGrow(dev, disklabel.Area{
	Start: start, Sectors: sectors, DiskSectors: diskSectors,
})
if err != nil {
	// Refused: nothing was written.
}
err = g.Apply(dev) // one 512-byte write, or none
```

The plan extends the last partition and the OpenBSD bounds to the end of the
area, and records the new disk size. It writes the label sector only; no other
byte of it changes but those fields and the checksum. The DUID is kept.

A disk with no MBR keeps its label at sector 1: pass `Start: 0` and the disk
size for both `Sectors` and `DiskSectors`. Nothing in the API reads an MBR.
Such a label must have `boundstart` 0: any other value is refused with
`ErrBounds`.

`PlanGrow` trusts the `Area` it is given: an MBR partition that the label does
not list is not seen, so validate the A6 entry first.

`Apply` takes only a plan that `PlanGrow` returned (`ErrUnplanned` otherwise).
At securelevel 2 the raw disk cannot be opened for writing (`EPERM`).

Only the partition that ends last can grow. On a disk where swap follows `/`,
`/` cannot.

The filesystem is grown separately, with `growfs(8)`, on an unmounted
partition. `growfs` leaves it marked unclean: run `fsck_ffs` (`-p` is enough)
before mounting it again.

**The running kernel keeps its own copy of the label** while any partition of
the disk is open: after `Apply`, make it read the label again (the
`DIOCRLDINFO` ioctl, or `disklabel -c sd0`) before `growfs(8)`.

`disklabel -R` cannot do the same job: it ignores the `boundstart` and
`boundend` lines and gives the disk a new DUID.

## FreeBSD and NetBSD labels

```go
// The caller names the variant, from what it knows or from the MBR type:
v, ok := disklabel.VariantOf(mbrType) // 0xA5 FreeBSD, 0xA6 OpenBSD, 0xA9 NetBSD
l, err := disklabel.ReadVariant(dev, v, area)
g, err := disklabel.PlanGrowVariant(dev, v, area) // v is FreeBSD, NetBSD or NetBSDRawC
err = g.Apply(dev)
```

The variant is **never guessed from the bytes**: FreeBSD and NetBSD labels are
structurally identical, and reading their 32-bit `fsize` as OpenBSD's high bits
of an offset or size would corrupt both. `Read` and `PlanGrow` remain OpenBSD's.
`NetBSD` is for ports whose whole-disk partition is `d` (x86), `NetBSDRawC` for
those where it is `c`. `VariantOf(0xA9)` gives `NetBSD`.

FreeBSD offsets may be relative to the slice or absolute; as the kernel does,
the offset of `c` is subtracted from all of them, and the returned offsets are
absolute to the disk. NetBSD offsets are absolute. On x86 the NetBSD kernel
replaces `c` in memory with the MBR partition whatever the label says, so
`disklabel(8)` can show a `c` that differs from the one read from the disk.

A wrong variant is refused only where the label shows it: an OpenBSD label by
its version field, a FreeBSD label with relative offsets named `NetBSDRawC` by a
partition lying across the start of the area. Other mistakes can go unseen, so
take the variant from the MBR type or from knowledge of the disk.

NetBSD's kernel looks for a label in the first three sectors of each 0xA9
partition and of the disk. `PlanGrowVariant` reads the same places (pass the
start of every further 0xA9 partition as `others`, including those inside
extended partitions: an omitted one keeps its old label, unnoticed), refuses
labels that disagree, and rewrites each copy, one sector per write. After an
interrupted `Apply`, planning again finishes the job. That relies on a sector
being written whole or not at all; a copy lying across two sectors whose growth
would change both is refused (`ErrNotAtomic`).

**On a running system, do not use this to write.** FreeBSD's GEOM refuses raw
writes to a mounted disk: call `gpart recover`, `gpart resize` and
`gpart commit`. (`bsdlabel(8)` is documented as not available from FreeBSD 16.)
On NetBSD the kernel's label is changed through `disklabel(8)` (`DIOCWDINFO`),
and GPT disks through `gpt(8)` and `dkctl(8)`. The library is for offline
images and for parsing.

| Layout | Parsed | Grown | Proven on the real system |
|---|---|---|---|
| OpenBSD amd64/arm64, label in MBR 0xA6 | yes | yes | yes, OpenBSD 7.9 |
| FreeBSD, label in MBR 0xA5 (legacy installs) | yes | yes | yes, FreeBSD 14.3 |
| NetBSD x86, label in MBR 0xA9, `d` is the disk | yes | yes | yes, NetBSD 10.1 |
| NetBSD ports where `c` is the disk (`NetBSDRawC`) | yes | yes | no |
| NetBSD several 0xA9 partitions or label copies | yes | yes | no, unit tests only |
| FreeBSD label inside a GPT partition | with its area | not tested | no |

Every variant refuses a bad checksum, a slot count outside the system's
limits, a FreeBSD partition below `c`, a NetBSD whole-disk partition not at 0,
a partition outside its area, NetBSD copies that disagree, a last partition
that is not FFS, and anything beyond 32 bits (about 2 TiB).

## Support (OpenBSD)

| | |
|---|---|
| Read and validate a label | yes |
| Little-endian labels in an MBR A6 partition | yes |
| 48-bit offsets and sizes | yes |
| Grow the last partition, type 4.2BSD | yes |
| Sector size other than 512 | refused |
| Big-endian labels | refused |
| Version 0 labels | refused |
| Creating, adding, moving or shrinking partitions | no |
| Finding the A6 partition (MBR, GPT) | no, the caller's |
| Telling whether a partition is mounted or is root | no, the caller's |

Every refusal is a typed error wrapping `ErrDisklabel`: `ErrNoLabel`,
`ErrByteOrder`, `ErrMalformed`, `ErrSectorSize`, `ErrOverlap`, `ErrBounds`,
`ErrBeyondDisk`, `ErrNoPartition`, `ErrNotFFS`, `ErrShrink`, `ErrExtracted`,
`ErrUnplanned`, and for FreeBSD and NetBSD labels `ErrVariant`,
`ErrOutsideSlice`, `ErrDisagree`, `ErrTooBig`, `ErrNotAtomic`.

`Read` accepts a label extracted from a larger one (`D_EXTRACT`), which may not
list every partition; only `PlanGrow` refuses it.

## Tests

Unit tests and a fuzz target run on every architecture in CI. On OpenBSD a
[vnd(4)](https://man.openbsd.org/vnd.4) test (`-vnd`, root) checks the library
against the real tools: it reads a label `disklabel -R` wrote, grows it, has
`disklabel` read the result, runs `growfs` and `fsck`, and compares the content.
On FreeBSD (`md(4)`, `gpart`, `bsdlabel`, `growfs`) and NetBSD (`vnd(4)`,
`fdisk`, `disklabel`, `resize_ffs`) the same is done with `-vm`.

## Sources

For FreeBSD and NetBSD: `sys/geom/part/g_part_bsd.c`, `sys/sys/disklabel.h` and
`sbin/bsdlabel/bsdlabel.c` of FreeBSD; `sys/sys/disklabel.h` and
`sys/kern/subr_disk_mbr.c` of NetBSD.

For OpenBSD:

`sys/sys/disklabel.h`, `sys/arch/amd64/include/disklabel.h`,
`sys/kern/subr_disk.c` (`readdoslabel`, `checklabel`, `dkcksum`,
`setdisklabel`), `sys/arch/amd64/amd64/disksubr.c` (`writedisklabel`),
`sys/scsi/sd.c` and `sbin/disklabel/disklabel.c` of OpenBSD.

## Roadmap

- 4096-byte sectors.
- Labels in a GPT partition, once tested against OpenBSD.

## Licence

BSD-3-Clause.
