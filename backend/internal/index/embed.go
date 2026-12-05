package index

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// EmbedSettings tunes semantic (embedding) search. Like ContentSettings it is
// one struct, each field a row in the settings table under "embed.", a missing
// row meaning the default. There is deliberately no model setting: the
// installer pins one model and the schema fixes its dimension.
type EmbedSettings struct {
	// Enabled turns embedding and semantic search on. Off until the local
	// model service is installed.
	Enabled bool `json:"enabled"`
	// Endpoint is the model service's base URL (it serves /v1/embeddings).
	// Only loopback addresses are accepted: chunk text is sent there, and
	// nothing may leave this machine.
	Endpoint string `json:"endpoint"`
	// MaxChunksPerFile bounds the embedding work spent on one huge file; the
	// rest of its chunks stay searchable by keyword only.
	MaxChunksPerFile int `json:"maxChunksPerFile"`
}

const (
	maxMaxChunksPerFile = 10_000
	embedKeyPrefix      = "embed."
)

// DefaultEmbedSettings are what a fresh install runs with.
func DefaultEmbedSettings() EmbedSettings {
	return EmbedSettings{
		Endpoint:         "http://127.0.0.1:8081",
		MaxChunksPerFile: 200,
	}
}

// Validate rejects values outside the supported ranges, and any endpoint that
// isn't plain http to this machine.
func (e EmbedSettings) Validate() error {
	if e.MaxChunksPerFile < 1 || e.MaxChunksPerFile > maxMaxChunksPerFile {
		return fmt.Errorf("%w: maxChunksPerFile must be between 1 and %d", ErrInvalidSettings, maxMaxChunksPerFile)
	}
	u, err := url.Parse(e.Endpoint)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: endpoint must be a plain http://host:port address", ErrInvalidSettings)
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%w: endpoint port must be between 1 and 65535", ErrInvalidSettings)
		}
	}
	// Host names are case-insensitive and may end in a dot; an IP literal is
	// taken exactly as written, since a trailing dot would make it a name that
	// DNS could resolve anywhere.
	host := u.Hostname()
	if name := strings.ToLower(host); name != "localhost" && name != "localhost." {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("%w: endpoint must be on this machine (localhost, 127.0.0.1 or ::1); file text is never sent elsewhere", ErrInvalidSettings)
		}
	}
	return nil
}

// EmbedSettings loads the saved settings, defaults filling any gaps.
func (idx *Index) EmbedSettings() (EmbedSettings, error) {
	es := DefaultEmbedSettings()

	rows, err := idx.db.Query(`SELECT key, value FROM settings WHERE key LIKE 'embed.%'`)
	if err != nil {
		return es, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return es, err
		}
		var perr error
		switch strings.TrimPrefix(key, embedKeyPrefix) {
		case "enabled":
			es.Enabled, perr = strconv.ParseBool(value)
		case "endpoint":
			es.Endpoint = value
		case "max_chunks_per_file":
			es.MaxChunksPerFile, perr = strconv.Atoi(value)
		}
		if perr != nil {
			return es, fmt.Errorf("setting %s: %w", key, perr)
		}
	}
	return es, rows.Err()
}

// SetEmbedSettings validates and saves es, all keys in one transaction.
func (idx *Index) SetEmbedSettings(es EmbedSettings) error {
	if err := es.Validate(); err != nil {
		return err
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveEmbedSettings(tx, es); err != nil {
		return err
	}
	return tx.Commit()
}

// SetSettings validates both areas, then saves them in one transaction, so a
// storage error can't leave one saved and the other not.
func (idx *Index) SetSettings(cs ContentSettings, es EmbedSettings) error {
	if err := errors.Join(cs.Validate(), es.Validate()); err != nil {
		return err
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveContentSettings(tx, cs); err != nil {
		return err
	}
	if err := saveEmbedSettings(tx, es); err != nil {
		return err
	}
	return tx.Commit()
}

// saveEmbedSettings writes es, which must already be valid. Validation allows
// at most one trailing slash on the endpoint; it's dropped so it's stored one way.
func saveEmbedSettings(tx *sql.Tx, es EmbedSettings) error {
	now := time.Now().UTC()
	for key, value := range map[string]string{
		"enabled":             strconv.FormatBool(es.Enabled),
		"endpoint":            strings.TrimSuffix(es.Endpoint, "/"),
		"max_chunks_per_file": strconv.Itoa(es.MaxChunksPerFile),
	} {
		if err := upsertSetting(tx, embedKeyPrefix+key, value, now); err != nil {
			return err
		}
	}
	return nil
}
