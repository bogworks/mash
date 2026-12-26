//go:build !unix

package config

func checkConfigMode(string, func(string, ...any)) {}
