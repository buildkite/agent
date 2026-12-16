//go:build !unix

package clicommand

func reexecToScrubToken(flag, envVar string) error {
	return nil
}
