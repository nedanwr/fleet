//go:build !windows

package install

// The binary's folder is on the default PATH here.

func AddToPath(string) (bool, error) { return false, nil }

func RemoveFromPath(string) error { return nil }

func AnnouncePath() {}
