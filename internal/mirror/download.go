package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Bayes-Cluster/momos/internal/config"
)

var downloadClient = &http.Client{Timeout: 30 * time.Minute}

// Download streams an artifact into a temporary file. The caller owns the
// file and removes it after upload. Failed downloads remove the partial file.
func Download(ctx context.Context, client *http.Client, sourceURL string) (string, error) {
	if _, err := config.ParseHTTPURL(sourceURL); err != nil {
		return "", err
	}
	if client == nil {
		client = downloadClient
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned HTTP %d", response.StatusCode)
	}
	file, err := os.CreateTemp("", "momos-download-*")
	if err != nil {
		return "", err
	}
	written, copyErr := io.Copy(file, response.Body)
	closeErr := file.Close()
	if written == 0 && copyErr == nil {
		copyErr = errors.New("empty download")
	}
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}
