package instances

import "golang.org/x/sys/unix"

func exchangeGuestDirectories(staged, current string) error {
	return unix.RenamexNp(staged, current, unix.RENAME_SWAP)
}
