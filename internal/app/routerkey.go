package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultRouterAddr is the dedicated loopback address for the local OpenAI-compatible router (project block 18010-18019).
	DefaultRouterAddr = "127.0.0.1:18011"
	// RouterProviderID is the single unified provider ID synced into ZCode's provider_config.json.
	RouterProviderID = "llms"
)

// RouterKeyPath returns the path to the local 0600 router API key file (excluded from Git).
func RouterKeyPath(rootDir string) string {
	return filepath.Join(rootDir, "llms.router.key")
}

// ReadRouterKey reads the existing local router API key without creating one.
func ReadRouterKey(rootDir string) (string, error) {
	raw, err := os.ReadFile(RouterKeyPath(rootDir))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("llms.router.key пуст")
	}
	return key, nil
}

// EnsureRouterKey reads llms.router.key or generates a new random 32-byte hex key (0600).
func EnsureRouterKey(rootDir string) (string, error) {
	if key, err := ReadRouterKey(rootDir); err == nil {
		return key, nil
	} else if !os.IsNotExist(err) && !strings.Contains(err.Error(), "пуст") {
		return "", err
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	key := "llms-" + hex.EncodeToString(buf[:])
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return "", err
	}
	path := RouterKeyPath(rootDir)
	tmp, err := os.CreateTemp(rootDir, ".router-key-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(key + "\n"); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return key, nil
}

// ProbeRouter checks GET /v1/models on the local router with its Bearer key.
func ProbeRouter(ctx context.Context, addr, apiKey string) ([]string, error) {
	if strings.TrimSpace(addr) == "" {
		addr = DefaultRouterAddr
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}
