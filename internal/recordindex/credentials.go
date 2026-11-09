package recordindex

import (
	"errors"
	"io"
	"os"
	"strings"
)

func ReadPasswordFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("password file is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("password file could not be opened")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 8195))
	if err != nil {
		return "", errors.New("password file could not be read")
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if password == "" || len(password) > 8192 || strings.ContainsAny(password, "\r\n\x00") {
		return "", errors.New("password must be a nonempty single line of at most 8192 bytes")
	}
	return password, nil
}
