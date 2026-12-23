//go:build unix

package gateway

import (
	"fmt"
	"os"
	"syscall"

	"github.com/keakon/chord-gateway/internal/im"
)

func preparePrivateLogFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, im.PrivateFileMode)
	if err != nil {
		return fmt.Errorf("create log file: %w", err)
	}
	chmodErr := f.Chmod(im.PrivateFileMode)
	closeErr := f.Close()
	if chmodErr != nil {
		return fmt.Errorf("restrict log file permissions: %w", chmodErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close log file: %w", closeErr)
	}
	return nil
}
