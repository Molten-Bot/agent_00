//go:build !linux

package execx

func beforeProcessReap(int, func(int)) {}
