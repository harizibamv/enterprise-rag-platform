package config

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEveryAlertHasARunbookSection(t *testing.T) {
	alerts, err := os.ReadFile("../../../../deploy/prometheus/alerts.yml")
	require.NoError(t, err)
	runbook, err := os.ReadFile("../../../../docs/RUNBOOK.md")
	require.NoError(t, err)
	sections := regexp.MustCompile(`See the runbook, section ([^."]+)\.`).FindAllStringSubmatch(string(alerts), -1)
	require.Len(t, sections, strings.Count(string(alerts), "- alert:"))
	for _, s := range sections {
		require.Contains(t, string(runbook), "\n## "+s[1]+"\n")
	}
}
