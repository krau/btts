package oauth

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const maxStateFileBytes = 16 << 20

type refreshFamily struct {
	FamilyID     string    `json:"family_id"`
	ClientID     string    `json:"client_id"`
	Public       bool      `json:"public,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	Grant        Grant     `json:"grant"`
	Generation   int       `json:"generation"`
	CreatedAt    time.Time `json:"created_at,omitzero"`
	RotatedAt    time.Time `json:"rotated_at,omitzero"`
	Revoked      bool      `json:"revoked,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	MaxExpiresAt time.Time `json:"max_expires_at,omitzero"`
}

type persistedClient struct {
	ClientID                string    `json:"client_id"`
	ClientSecretHashHex     string    `json:"client_secret_hash,omitempty"`
	HasSecret               bool      `json:"has_secret,omitempty"`
	ClientName              string    `json:"client_name,omitempty"`
	RedirectURIs            []string  `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	Authorized              bool      `json:"authorized,omitempty"`
	CreatedAt               time.Time `json:"created_at"`
	LastUsedAt              time.Time `json:"last_used_at,omitzero"`
}

type persistedState struct {
	Version         int               `json:"version"`
	Clients         []persistedClient `json:"clients"`
	RefreshFamilies []refreshFamily   `json:"refresh_families"`
}

func expandHomePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("resolve home directory for %q: %w", p, err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func (s *Server) loadState() error {
	if s.stateFile == "" {
		return nil
	}
	info, err := os.Lstat(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat oauth state file %q: %w", s.stateFile, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("oauth state file %q must be a regular file", s.stateFile)
	}

	f, err := openReadNoFollow(s.stateFile)
	if err != nil {
		return fmt.Errorf("open oauth state file %q: %w", s.stateFile, err)
	}
	defer f.Close()

	openedInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat opened oauth state file %q: %w", s.stateFile, err)
	}
	if !openedInfo.Mode().IsRegular() {
		return fmt.Errorf("oauth state file %q must be a regular file", s.stateFile)
	}
	if runtime.GOOS != "windows" && openedInfo.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			return fmt.Errorf("chmod oauth state file %q: %w", s.stateFile, err)
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxStateFileBytes+1))
	if err != nil {
		return fmt.Errorf("read oauth state file %q: %w", s.stateFile, err)
	}
	if len(raw) > maxStateFileBytes {
		return fmt.Errorf("oauth state file %q exceeds %d bytes", s.stateFile, maxStateFileBytes)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}

	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("decode oauth state file %q: %w", s.stateFile, err)
	}

	now := s.now()
	for _, pc := range st.Clients {
		if pc.ClientID == "" || pc.ClientID == s.staticClientID {
			continue
		}
		rc := &registeredClient{
			ClientID:                pc.ClientID,
			HasSecret:               pc.HasSecret,
			ClientName:              pc.ClientName,
			RedirectURIs:            append([]string(nil), pc.RedirectURIs...),
			TokenEndpointAuthMethod: pc.TokenEndpointAuthMethod,
			Authorized:              pc.Authorized,
			CreatedAt:               pc.CreatedAt,
			LastUsedAt:              pc.LastUsedAt,
		}
		if pc.HasSecret {
			hashBytes, err := hex.DecodeString(pc.ClientSecretHashHex)
			if err != nil || len(hashBytes) != len(rc.ClientSecretHash) {
				continue
			}
			copy(rc.ClientSecretHash[:], hashBytes)
		}
		s.clients[rc.ClientID] = rc
		s.dynamicOrder = append(s.dynamicOrder, rc.ClientID)
	}

	for _, rf := range st.RefreshFamilies {
		if rf.FamilyID == "" || rf.ClientID == "" || now.After(rf.ExpiresAt) {
			continue
		}
		cp := rf
		if cp.MaxExpiresAt.IsZero() {
			// Legacy state entries without MaxExpiresAt are capped at their existing ExpiresAt.
			cp.MaxExpiresAt = cp.ExpiresAt
		}
		if now.After(cp.MaxExpiresAt) {
			continue
		}
		cp.Grant = cloneGrant(rf.Grant)
		s.refreshFamilies[rf.FamilyID] = &cp
	}
	return nil
}

func (s *Server) saveStateLocked() error {
	if s.stateFile == "" {
		return nil
	}
	now := s.now()
	s.pruneExpiredFamiliesLocked(now)

	st := persistedState{
		Version: 1,
	}
	for _, cid := range s.dynamicOrder {
		rc, ok := s.clients[cid]
		if !ok || rc.Static {
			continue
		}
		pc := persistedClient{
			ClientID:                rc.ClientID,
			HasSecret:               rc.HasSecret,
			ClientName:              rc.ClientName,
			RedirectURIs:            rc.RedirectURIs,
			TokenEndpointAuthMethod: rc.TokenEndpointAuthMethod,
			Authorized:              rc.Authorized,
			CreatedAt:               rc.CreatedAt,
			LastUsedAt:              rc.LastUsedAt,
		}
		if rc.HasSecret {
			pc.ClientSecretHashHex = hex.EncodeToString(rc.ClientSecretHash[:])
		}
		st.Clients = append(st.Clients, pc)
	}
	for _, rf := range s.refreshFamilies {
		cp := *rf
		cp.Grant = cloneGrant(rf.Grant)
		st.RefreshFamilies = append(st.RefreshFamilies, cp)
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal oauth state: %w", err)
	}

	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create oauth state dir %q: %w", dir, err)
	}
	if info, err := os.Lstat(s.stateFile); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("oauth state file %q must be a regular file", s.stateFile)
	}

	tmp, err := os.CreateTemp(dir, ".btts-mcp-oauth-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp oauth state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp oauth state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp oauth state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp oauth state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp oauth state file: %w", err)
	}
	if err := os.Rename(tmpName, s.stateFile); err != nil {
		return fmt.Errorf("replace oauth state file: %w", err)
	}
	cleanupTmp = false
	syncDir(dir)
	return nil
}

func (s *Server) pruneExpiredFamiliesLocked(now time.Time) {
	for fid, rf := range s.refreshFamilies {
		if now.After(rf.ExpiresAt) || (!rf.MaxExpiresAt.IsZero() && now.After(rf.MaxExpiresAt)) {
			delete(s.refreshFamilies, fid)
		}
	}
}
