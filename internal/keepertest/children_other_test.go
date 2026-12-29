//go:build !linux && !darwin

package keepertest

func children(int) []int { return nil }
