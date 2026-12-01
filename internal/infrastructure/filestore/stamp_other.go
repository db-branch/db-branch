//go:build !unix

package filestore

import "io/fs"

func fileStampID(fs.FileInfo) string {
	return ""
}
