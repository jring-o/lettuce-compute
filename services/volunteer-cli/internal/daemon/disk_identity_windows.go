package daemon

import (
	"io/fs"

	"golang.org/x/sys/windows"
)

// Directory metadata on Windows does not include a file index. Request
// attributes only and share all access, including renames during a scan.
func linkedFileID(path string, _ fs.FileInfo) ([2]uint64, bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return [2]uint64{}, false
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return [2]uint64{}, false
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.NumberOfLinks < 2 {
		return [2]uint64{}, false
	}
	index := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	return [2]uint64{uint64(info.VolumeSerialNumber), index}, index != 0
}
