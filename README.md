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

## Support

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
`ErrUnplanned`.

## Tests

Unit tests and a fuzz target run on every architecture in CI. On OpenBSD a
[vnd(4)](https://man.openbsd.org/vnd.4) test (`-vnd`, root) checks the library
against the real tools: it reads a label `disklabel -R` wrote, grows it, has
`disklabel` read the result, runs `growfs` and `fsck`, and compares the content.

## Sources

`sys/sys/disklabel.h`, `sys/arch/amd64/include/disklabel.h`,
`sys/kern/subr_disk.c` (`readdoslabel`, `checklabel`, `dkcksum`,
`setdisklabel`), `sys/arch/amd64/amd64/disksubr.c` (`writedisklabel`),
`sys/scsi/sd.c` and `sbin/disklabel/disklabel.c` of OpenBSD.

## Roadmap

- 4096-byte sectors.
- Labels in a GPT partition, once tested against OpenBSD.

## Licence

BSD-3-Clause.
