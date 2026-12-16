//go:build !unix

package gitcache

import "io/fs"

func diskFree(string) (int64, bool) { return 0, false }

func diskUsage(info fs.FileInfo) int64 { return info.Size() }
