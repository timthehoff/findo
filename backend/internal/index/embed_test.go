package index

import (
	"errors"
	"strings"
	"testing"
)

func TestEmbedSettingsDefaultsWhenNothingSaved(t *testing.T) {
	idx := openTest(t)
	got, err := idx.EmbedSettings()
	if err != nil {
		t.Fatal(err)
	}
	if got != DefaultEmbedSettings() {
		t.Fatalf("got %+v, want defaults %+v", got, DefaultEmbedSettings())
	}
	if got.Enabled || got.Endpoint != "http://127.0.0.1:8081" || got.MaxChunksPerFile != 200 {
		t.Fatalf("defaults drifted from the documented off / 127.0.0.1:8081 / 200 chunks: %+v", got)
	}
}

func TestEmbedSettingsRoundTripAndDoNotTouchContentSettings(t *testing.T) {
	idx := openTest(t)
	want := EmbedSettings{Enabled: true, Endpoint: "http://localhost:9000", MaxChunksPerFile: 50}
	if err := idx.SetEmbedSettings(want); err != nil {
		t.Fatal(err)
	}
	if got, err := idx.EmbedSettings(); err != nil || got != want {
		t.Fatalf("got %+v err=%v, want %+v", got, err, want)
	}
	if got, _ := idx.ContentSettings(); got != DefaultContentSettings() {
		t.Fatalf("saving embed settings changed content settings: %+v", got)
	}

	// Saving again overwrites rather than duplicating rows; a trailing slash
	// is stored without it.
	want.Endpoint = "http://[::1]:9000"
	if err := idx.SetEmbedSettings(EmbedSettings{Enabled: true, Endpoint: want.Endpoint + "/", MaxChunksPerFile: 50}); err != nil {
		t.Fatal(err)
	}
	if got, _ := idx.EmbedSettings(); got != want {
		t.Fatalf("after overwrite got %+v, want %+v", got, want)
	}
	var n int
	if err := idx.db.QueryRow(`SELECT count(*) FROM settings WHERE key LIKE 'embed.%'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("embed rows = %d err=%v, want 3", n, err)
	}
}

func TestEmbedSettingsValidation(t *testing.T) {
	idx := openTest(t)
	ok := DefaultEmbedSettings()
	for name, mutate := range map[string]func(*EmbedSettings){
		"no chunks":            func(e *EmbedSettings) { e.MaxChunksPerFile = 0 },
		"too many chunks":      func(e *EmbedSettings) { e.MaxChunksPerFile = 10_001 },
		"empty endpoint":       func(e *EmbedSettings) { e.Endpoint = "" },
		"not a url":            func(e *EmbedSettings) { e.Endpoint = "::" },
		"https":                func(e *EmbedSettings) { e.Endpoint = "https://127.0.0.1:8081" },
		"no host":              func(e *EmbedSettings) { e.Endpoint = "http://" },
		"another machine":      func(e *EmbedSettings) { e.Endpoint = "http://192.168.1.20:8081" },
		"a public name":        func(e *EmbedSettings) { e.Endpoint = "http://api.example.com" },
		"loopback in the name": func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1.example.com:8081" },
		"credentials":          func(e *EmbedSettings) { e.Endpoint = "http://user:pw@127.0.0.1:8081" },
		"a path":               func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1:8081/v1" },
		"a query":              func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1:8081?x=1" },
		"unspecified address":  func(e *EmbedSettings) { e.Endpoint = "http://0.0.0.0:8081" },
		"loopback look-alike":  func(e *EmbedSettings) { e.Endpoint = "http://localhost.evil.test:8081" },
		"port zero":            func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1:0" },
		"port too large":       func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1:65536" },
		"two trailing slashes": func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1:8081//" },
		"an IP with a dot":     func(e *EmbedSettings) { e.Endpoint = "http://127.0.0.1.:8081" },
	} {
		e := ok
		mutate(&e)
		err := idx.SetEmbedSettings(e)
		if !errors.Is(err, ErrInvalidSettings) {
			t.Errorf("%s: err = %v, want ErrInvalidSettings", name, err)
		}
	}
	if got, _ := idx.EmbedSettings(); got != ok {
		t.Fatalf("rejected values were saved: %+v", got)
	}
	for _, good := range []string{
		"http://127.0.0.1:8081", "http://127.8.8.8", "http://localhost", "http://[::1]:8081/",
		"http://LocalHost:8081", "http://localhost.:8081", "http://127.0.0.1:65535",
	} {
		e := ok
		e.Endpoint = good
		if err := idx.SetEmbedSettings(e); err != nil {
			t.Errorf("%s rejected: %v", good, err)
		}
	}
}

// vec builds a 768-dimension pgvector literal with one non-zero component.
func vec(hot int) string {
	parts := make([]string, 768)
	for i := range parts {
		parts[i] = "0"
	}
	parts[hot] = "1"
	return "[" + strings.Join(parts, ",") + "]"
}

func TestEmbeddingsFollowTheirChunks(t *testing.T) {
	idx := openTest(t)
	vol := optedInVolume(t, idx, "nas")
	seedFiles(t, idx, vol, File{Path: "a.txt", Size: 1, ModTime: 1}, File{Path: "b.txt", Size: 1, ModTime: 1})
	for _, f := range []string{"a.txt", "b.txt"} {
		if err := idx.SaveContent(vol, f, 1, 1, []string{"one", "two"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.db.Exec(`INSERT INTO chunk_embeddings (chunk_id, volume_id, emb) SELECT id, volume_id, $1::vector FROM chunks`, vec(0)); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := idx.db.QueryRow(`SELECT count(*) FROM chunk_embeddings`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 4 {
		t.Fatalf("embeddings = %d, want 4", count())
	}

	// Rewriting a file replaces its chunks, so its embeddings go and it is
	// queued for embedding again.
	if err := idx.SaveContent(vol, "a.txt", 2, 2, []string{"rewritten"}); err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("after rewriting a.txt embeddings = %d, want 2 (only b.txt's)", count())
	}

	// So do deleting the file, and opting the volume out of content indexing.
	if err := idx.Delete(vol, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("after deleting b.txt embeddings = %d, want 0", count())
	}
	if err := idx.SaveContent(vol, "a.txt", 3, 3, []string{"again"}); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(`INSERT INTO chunk_embeddings (chunk_id, volume_id, emb) SELECT id, volume_id, $1::vector FROM chunks`, vec(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SetVolumeContentIndex(vol, false); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("after opting out embeddings = %d, want 0", count())
	}
}

func TestEmbeddingsAreFixedAtTheModelsDimensionAndSearchableByCosine(t *testing.T) {
	idx := openTest(t)
	vol := optedInVolume(t, idx, "nas")
	seedFiles(t, idx, vol, File{Path: "a.txt", Size: 1, ModTime: 1})
	if err := idx.SaveContent(vol, "a.txt", 1, 1, []string{"x", "y", "z"}); err != nil {
		t.Fatal(err)
	}

	if _, err := idx.db.Exec(`INSERT INTO chunk_embeddings (chunk_id, volume_id, emb) SELECT id, volume_id, '[1,2,3]' FROM chunks LIMIT 1`); err == nil {
		t.Fatal("a 3-dimension vector was accepted; the column must be 768")
	}

	// chunk seq 0, 1, 2 point along axes 0, 1, 2; the query leans toward axis 1.
	if _, err := idx.db.Exec(`INSERT INTO chunk_embeddings (chunk_id, volume_id, emb)
		SELECT id, volume_id, CASE seq WHEN 0 THEN $1 WHEN 1 THEN $2 ELSE $3 END::vector FROM chunks`, vec(0), vec(1), vec(2)); err != nil {
		t.Fatal(err)
	}
	var seq int
	if err := idx.db.QueryRow(`SELECT c.seq FROM chunk_embeddings e JOIN chunks c ON c.id = e.chunk_id
		WHERE e.volume_id = $2 ORDER BY e.emb <=> $1::vector LIMIT 1`, vec(1), vol).Scan(&seq); err != nil || seq != 1 {
		t.Fatalf("nearest chunk seq = %d err=%v, want 1", seq, err)
	}

	// The approximate index exists, so step 5's queries can use it.
	var n int
	if err := idx.db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'chunk_embeddings' AND indexdef LIKE '%hnsw%vector_cosine_ops%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("hnsw cosine index count = %d err=%v, want 1", n, err)
	}
}

func TestSetSettingsSavesBothAreasOrNeither(t *testing.T) {
	idx := openTest(t)
	cs, es := DefaultContentSettings(), DefaultEmbedSettings()
	cs.Workers = 3
	es.Enabled = true
	if err := idx.SetSettings(cs, es); err != nil {
		t.Fatal(err)
	}
	if got, _ := idx.ContentSettings(); got != cs {
		t.Fatalf("content = %+v, want %+v", got, cs)
	}
	if got, _ := idx.EmbedSettings(); got != es {
		t.Fatalf("embed = %+v, want %+v", got, es)
	}

	// A bad value in either area saves nothing.
	badContent, badEmbed := cs, es
	badContent.Workers, badEmbed.Endpoint = 99, "http://203.0.113.9:8081"
	good := cs
	good.Workers = 2
	for name, args := range map[string][2]interface{}{
		"bad content": {badContent, es},
		"bad embed":   {good, badEmbed},
	} {
		if err := idx.SetSettings(args[0].(ContentSettings), args[1].(EmbedSettings)); !errors.Is(err, ErrInvalidSettings) {
			t.Errorf("%s: err = %v, want ErrInvalidSettings", name, err)
		}
	}
	if got, _ := idx.ContentSettings(); got != cs {
		t.Fatalf("a rejected save changed content settings: %+v", got)
	}

	// A storage error while writing the embed rows rolls the content rows back too.
	if _, err := idx.db.Exec(`CREATE FUNCTION fail_embed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(`CREATE TRIGGER fail_embed BEFORE INSERT OR UPDATE ON settings
		FOR EACH ROW WHEN (NEW.key LIKE 'embed.%') EXECUTE FUNCTION fail_embed()`); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetSettings(good, es); err == nil || errors.Is(err, ErrInvalidSettings) {
		t.Fatalf("err = %v, want a storage error", err)
	}
	if got, _ := idx.ContentSettings(); got != cs {
		t.Fatalf("content settings = %+v after a failed embed write, want the old %+v (one transaction)", got, cs)
	}
}
