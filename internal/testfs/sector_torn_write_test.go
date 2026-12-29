package testfs_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// sectorBytes is the device sector a torn page write is cut at: the unit a
// 512e/4Kn disk writes atomically, so a crash mid-write of a 16 KiB page
// leaves whole sectors of the new image followed by the old one.
const sectorBytes = 512

// TestFS_SectorTornPageWrite tears a 16 KiB page write at a sector boundary
// through the pagefile seam (Rule.ShortWrite = k sectors): only the leading k
// sectors of the new image persist, every later byte keeps the old image, and
// the page's checksum then fails — the torn page that only a full-page image
// in the WAL can repair (sprint 382 task 3479; storage format §14.3).
func TestFS_SectorTornPageWrite(t *testing.T) {
	const pageNo = 1
	for _, sectors := range []int{1, 7, pagefile.PageSize/sectorBytes - 1} {
		t.Run(fmt.Sprintf("%d sectors", sectors), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nodes.bin")
			fsys := testfs.NewFS(testfs.FSOptions{})
			t.Cleanup(func() { _ = fsys.Close() })
			pfs := testfs.NewPageFS(fsys)
			f, err := pfs.OpenFile(path, os.O_RDWR|os.O_CREATE, pagefile.Buffered)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			var oldImg, newImg [pagefile.PageSize]byte
			for i := range oldImg {
				oldImg[i], newImg[i] = 0x55, 0xAA
			}
			pagefile.SetCRC(&oldImg, pageNo, pagefile.FileKindNodes, 0)
			pagefile.SetCRC(&newImg, pageNo, pagefile.FileKindNodes, 0)
			off := int64(pageNo) * pagefile.PageSize
			if _, err := f.WriteAt(oldImg[:], off); err != nil {
				t.Fatal(err)
			}
			fsys.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathBase("nodes.bin"),
				ShortWrite: sectors * sectorBytes, Err: testfs.ErrInjected, Times: 1})
			n, err := f.WriteAt(newImg[:], off)
			if n != sectors*sectorBytes || !errors.Is(err, testfs.ErrInjected) {
				t.Fatalf("torn write = %d, %v; want %d bytes and the injected error", n, err, sectors*sectorBytes)
			}
			var got [pagefile.PageSize]byte
			if _, err := f.ReadAt(got[:], off); err != nil {
				t.Fatal(err)
			}
			cut := sectors * sectorBytes
			if !bytes.Equal(got[:cut], newImg[:cut]) || !bytes.Equal(got[cut:], oldImg[cut:]) {
				t.Fatal("the page does not hold exactly the leading sectors of the new image over the old one")
			}
			if _, err := pagefile.VerifyCRC(&got, pageNo, pagefile.FileKindNodes, 0); err == nil {
				t.Fatal("a sector-torn page passes its checksum")
			}
		})
	}
}
