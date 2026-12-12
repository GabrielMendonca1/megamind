//go:build !windows

package engine

func longFolderPath(path string) (string, error) { return path, nil }
