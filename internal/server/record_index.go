package server

import (
	"fmt"
	"os"
	"strings"

	"tangled.org/arabica.social/arabica/internal/recordindex"
)

func recordIndexFromEnv() (*recordindex.Client, string, error) {
	endpoint := strings.TrimSpace(os.Getenv("ARABICA_RECORD_INDEX_URL"))
	passwordPath := strings.TrimSpace(os.Getenv("ARABICA_RECORD_INDEX_PASSWORD_FILE"))
	if endpoint == "" && passwordPath == "" {
		return nil, "", nil
	}
	if endpoint == "" || passwordPath == "" {
		return nil, "", fmt.Errorf("ARABICA_RECORD_INDEX_URL and ARABICA_RECORD_INDEX_PASSWORD_FILE must be configured together")
	}
	password, err := recordindex.ReadPasswordFile(passwordPath)
	if err != nil {
		return nil, "", fmt.Errorf("read record index credentials: %w", err)
	}
	client, err := recordindex.NewClient(endpoint, password)
	if err != nil {
		return nil, "", fmt.Errorf("invalid record index configuration")
	}
	return client, strings.TrimRight(endpoint, "/"), nil
}
