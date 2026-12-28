//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/lib/chunk"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/lib/parse"
	ragtest "enterprise-rag-platform/backend/internal/testing"
)

// Kills a real worker process at the start and at the end of every stage, starts healthy workers,
// and compares the final index with the source documents.
func TestR5_WorkerKilledAtEveryStageRecovers(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rag")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	require.NoError(t, err, string(out))
	docs, _ := corpus.Generate()
	docs = append(docs[:16:16], docs[len(docs)-3:]...)
	redis := ragtest.RedisAddress(t)

	for i, point := range []string{"doc.ingest:begin", "doc.ingest:worked", "doc.parse:begin", "doc.parse:worked", "doc.chunk:begin", "doc.chunk:worked",
		"doc.embed:begin", "doc.embed:worked", "doc.publish:begin", "doc.publish:worked"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			_, owner, db := ragtest.Database(t)
			folder := t.TempDir()
			require.NoError(t, corpus.Write(filepath.Join(folder, "kettleway"), docs))
			_, err := owner.Exec(t.Context(), "INSERT INTO tenants (id, external_id, name) VALUES ($1, 'kettleway', 'K')", uuid.New())
			require.NoError(t, err)
			blobs := t.TempDir()
			start := func(role string, extra ...string) (*exec.Cmd, *bytes.Buffer) {
				cmd := exec.CommandContext(context.WithoutCancel(t.Context()), bin, "worker", "--role="+role)
				cmd.Env = append(os.Environ(), append([]string{
					"RAG_ENV=test", "RAG_AUTH__LOCAL_SECRET=" + strings.Repeat("s", 32), "RAG_DATABASE__HOST=" + db.Host, "RAG_DATABASE__PORT=" + strconv.Itoa(db.Port),
					"RAG_DATABASE__NAME=" + db.Name, "RAG_DATABASE__PASSWORD=" + db.Password, "RAG_DATABASE__MAX_CONNS=6", "RAG_DATABASE__MIN_CONNS=0",
					"RAG_REDIS__ADDRESS=" + redis, "RAG_REDIS__DB=" + strconv.Itoa(i+1), "RAG_BLOB__ROOT=" + blobs, "RAG_INGEST__WATCH_ROOT=" + folder,
					"RAG_INGEST__CONCURRENCY=2", "RAG_INGEST__SWEEP_AFTER=3s", "RAG_INGEST__SYNC_INTERVAL=1s", "RAG_INGEST__RETRY_BASE=100ms",
					"RAG_SERVER__METRICS_PORT=" + freePort(t),
				}, extra...)...)
				log := &bytes.Buffer{}
				cmd.Stdout, cmd.Stderr = log, log
				require.NoError(t, cmd.Start())
				return cmd, log
			}
			keep := func(role string) {
				cmd, _ := start(role)
				t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			}
			victimRole, otherRole := "ingest", "embed"
			if strings.HasPrefix(point, "doc.embed") || strings.HasPrefix(point, "doc.publish") {
				victimRole, otherRole = otherRole, victimRole
			}
			victim, log := start(victimRole, "RAG_INGEST__CRASH_AT="+point)
			keep("maintenance")
			keep(otherRole)
			var exit *exec.ExitError
			require.ErrorAs(t, victim.Wait(), &exit)
			require.Equal(t, 137, exit.ExitCode(), log.String())
			keep(victimRole)

			count := func(q string) (n int) {
				require.NoError(t, owner.QueryRow(t.Context(), q).Scan(&n))
				return n
			}
			require.Eventually(t, func() bool {
				return count("SELECT count(*) FROM document_versions WHERE state = 'INDEXED'") == len(docs)
			}, 90*time.Second, 250*time.Millisecond, "not every document was indexed")

			want := map[string]bool{}
			for _, d := range docs {
				content, err := d.Content()
				require.NoError(t, err)
				doc, err := parse.Parse(d.Path, content)
				require.NoError(t, err)
				chunks, err := chunk.Split(doc, chunk.Structure)
				require.NoError(t, err)
				for _, c := range chunks {
					if guard.Scan(c.Heading+"\n"+c.Text) < guard.Hostile {
						want[d.Path+"\n"+c.Text] = true
					}
				}
			}
			rows, err := owner.Query(t.Context(), "SELECT d.source_item_id || E'\\n' || c.text FROM search_entries e JOIN chunks c ON c.id = e.chunk_id JOIN documents d ON d.id = e.document_id")
			require.NoError(t, err)
			got := 0
			for rows.Next() {
				var text string
				require.NoError(t, rows.Scan(&text))
				require.True(t, want[text], "unexpected entry")
				got++
			}
			require.NoError(t, errors.Join(rows.Err()))
			require.Equal(t, len(want), got, "each source passage exactly once")
			require.Equal(t, len(docs), count("SELECT count(*) FROM document_versions"))
		})
	}
}
