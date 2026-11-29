package workspace

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func manualFileID(file *os.File) (string, bool) {
	var s windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &s) != nil ||
		s.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		s.FileIndexHigh == 0 && s.FileIndexLow == 0 ||
		s.CreationTime.HighDateTime == 0 && s.CreationTime.LowDateTime == 0 {
		return "", false
	}
	return manualDigest([]byte(fmt.Sprintf("windows:%d:%d:%d:%d:%d", s.VolumeSerialNumber, s.FileIndexHigh, s.FileIndexLow, s.CreationTime.HighDateTime, s.CreationTime.LowDateTime))), true
}
