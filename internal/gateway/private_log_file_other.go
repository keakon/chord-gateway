//go:build !unix

package gateway

func preparePrivateLogFile(string) error {
	return nil
}
