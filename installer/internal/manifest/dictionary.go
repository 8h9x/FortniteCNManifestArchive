package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	DictionaryURL  = "https://raw.githubusercontent.com/8h9x/FortniteCNManifestArchive/refs/heads/main/dictionary.json"
	dictionaryFile = "dictionary.json"
)

type Dictionary []DictionaryEntry

type DictionaryEntry struct {
	CL          string `json:"cl"`
	WegameVer   string `json:"wegameVer"`
	ManifestURL string `json:"manifestUrl"`
}

// FetchDictionary downloads the build dictionary. If that fails, it falls back to
// a dictionary.json sitting in the working directory.
func FetchDictionary(ctx context.Context) (Dictionary, error) {
	data, err := fetchRemote(ctx)
	if err != nil {
		var localErr error
		if data, localErr = os.ReadFile(dictionaryFile); localErr != nil {
			return nil, fmt.Errorf("fetch dictionary: %w", err)
		}
	}
	return decodeDictionary(data)
}

func fetchRemote(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DictionaryURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s", resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func decodeDictionary(data []byte) (Dictionary, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	var dict Dictionary
	if err := json.Unmarshal(data, &dict); err != nil {
		return nil, fmt.Errorf("parse dictionary: %w", err)
	}
	if len(dict) == 0 {
		return nil, errors.New("dictionary is empty")
	}
	return dict, nil
}

// Find looks a build up by exact CL or WegameVer, then by case-insensitive substring of the CL.
func (d Dictionary) Find(query string) (DictionaryEntry, bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return DictionaryEntry{}, false
	}
	for _, e := range d {
		if strings.EqualFold(e.CL, q) || e.WegameVer == q {
			return e, true
		}
	}
	q = strings.ToLower(q)
	for _, e := range d {
		if strings.Contains(strings.ToLower(e.CL), q) {
			return e, true
		}
	}
	return DictionaryEntry{}, false
}
