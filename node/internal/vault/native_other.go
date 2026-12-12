//go:build !darwin && !windows && !linux

package vault

func native(string) Vault { return nil }
