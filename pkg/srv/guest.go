package srv

import "strings"

// GuestSSHArgs returns the ssh arguments that run command as root in the
// guest named name. Guest host keys stay out of known_hosts: every guest is a
// fresh VM under a fresh name, so a stored key is never checked again, and
// Tailscale already authenticates the peer. Storing them would grow the
// file by one line per guest, forever.
func GuestSSHArgs(name, command string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=5",
		"root@" + name,
		command,
	}
}

// ShellQuote quotes s as one POSIX shell word.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
