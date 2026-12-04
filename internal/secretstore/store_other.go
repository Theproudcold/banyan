//go:build !windows && !darwin

package secretstore

func openPlatformStore(dataDir string) (Store, error) {
	return NewEncryptedFileStore(dataDir)
}
