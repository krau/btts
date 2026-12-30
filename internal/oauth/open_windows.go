//go:build windows

package oauth

import "os"

func openReadNoFollow(path string) (*os.File, error) {
	return os.Open(path)
}

func syncDir(string) {}
