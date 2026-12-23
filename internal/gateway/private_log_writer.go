package gateway

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/keakon/golog"

	"github.com/keakon/chord-gateway/internal/im"
)

// newPrivateRotatingLogWriter restricts an existing log file before golog opens
// it. golog itself rejects a final symbolic link, creates rotated files as 0600,
// and serializes writes and rotation.
func newPrivateRotatingLogWriter(path string, maxSize uint64, backupCount uint8) (*golog.RotatingFileWriter, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, im.PrivateDirMode); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	if err := preparePrivateLogFile(path); err != nil {
		return nil, err
	}
	return golog.NewRotatingFileWriter(path, maxSize, backupCount)
}
