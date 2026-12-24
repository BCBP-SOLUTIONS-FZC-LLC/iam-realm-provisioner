package eventschema_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/eventschema"
)

// repoRoot resolves the repository root relative to this file's location.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(thisFile), "..", "..")
}

// TestAsyncAPIVsSchemaDrift is this service's asyncapi-vs-Glue drift gate
// substitute for CI environments without live AWS credentials (§13.4): it
// asserts api/asyncapi.yaml's 9 `send` message definitions on the
// iamTenantEvents channel name exactly the 9 events this service has an
// embedded JSON Schema for (internal/eventschema.ByEventType) — the same
// 9 names frozen in LLD §25. A mismatch here means either a new event was
// added to the AsyncAPI spec without a schema (or vice versa), which is
// exactly the class of drift the Glue-registry gate exists to catch.
func TestAsyncAPIVsSchemaDrift(t *testing.T) {
	specPath := filepath.Join(repoRoot(t), "api", "asyncapi.yaml")
	spec, err := os.ReadFile(specPath)
	require.NoError(t, err, "api/asyncapi.yaml must exist and be readable")

	// The iamTenantEvents channel's `messages:` block lists exactly the 9
	// produced event names as map keys (see api/asyncapi.yaml). Extract
	// them structurally rather than depending on a YAML library: find the
	// channel's messages block and pull each "  <Name>:\n    $ref:" pair.
	channelStart := regexp.MustCompile(`(?s)iamTenantEvents:.*?messages:\n(.*?)\n\n`).FindStringSubmatch(string(spec))
	require.Len(t, channelStart, 2, "could not locate iamTenantEvents channel's messages block in api/asyncapi.yaml")

	nameRe := regexp.MustCompile(`(?m)^      (\w+):\n`)
	matches := nameRe.FindAllStringSubmatch(channelStart[1], -1)
	require.NotEmpty(t, matches, "no message names found under iamTenantEvents.messages")

	var specNames []string
	for _, m := range matches {
		specNames = append(specNames, m[1])
	}
	sort.Strings(specNames)

	var schemaNames []string
	for name := range eventschema.ByEventType {
		schemaNames = append(schemaNames, name)
	}
	sort.Strings(schemaNames)

	assert.Equal(t, schemaNames, specNames,
		"api/asyncapi.yaml's iamTenantEvents.messages must name exactly the 9 events embedded in internal/eventschema — update both together on any change (§7.3, §25)")
}

// TestConsumedChannelsVsSchemaDrift complements TestAsyncAPIVsSchemaDrift for
// the consumed side: every consumer key in eventschema.ConsumedByConsumer must
// have a corresponding `receive` operation in api/asyncapi.yaml, and every
// event type in that consumer's schema map must appear as a message in the
// matching channel. This pins the platform-events contract for consumed
// queues: a new queue added to code without a spec entry, or an event type
// missing from the channel definition, fails the build rather than drifting
// silently.
func TestConsumedChannelsVsSchemaDrift(t *testing.T) {
	specPath := filepath.Join(repoRoot(t), "api", "asyncapi.yaml")
	spec, err := os.ReadFile(specPath)
	require.NoError(t, err, "api/asyncapi.yaml must exist and be readable")
	specStr := string(spec)

	// consumerToChannel maps each processed_events consumer name to the
	// AsyncAPI channel name that carries its events.  Add an entry here
	// whenever a new inbound SQS queue is wired.
	consumerToChannel := map[string]string{
		"membership": "membershipRealmQueue",
		"tenant":     "tenantRealmQueue",
		"billing":    "billingRealmQueue",
		"catalog":    "catalogRealmQueue",
	}

	// Verify every consumer in ConsumedByConsumer has a channel entry.
	for consumer := range eventschema.ConsumedByConsumer {
		channel, ok := consumerToChannel[consumer]
		assert.True(t, ok,
			"consumer %q is in ConsumedByConsumer but has no entry in consumerToChannel — add it and the matching channel in api/asyncapi.yaml",
			consumer)
		if !ok {
			continue
		}
		assert.Contains(t, specStr, channel+":",
			"asyncapi.yaml must define a channel named %q for consumer %q", channel, consumer)
	}

	// Verify no channel in consumerToChannel lacks a consumer schema.
	for consumer := range consumerToChannel {
		_, ok := eventschema.ConsumedByConsumer[consumer]
		assert.True(t, ok,
			"consumer %q is mapped in consumerToChannel but has no entry in ConsumedByConsumer — add its schemas or remove the mapping",
			consumer)
	}

	// For each consumer, verify every event type in its schema map appears
	// as a message reference in the asyncapi.yaml channel's messages block.
	channelMsgRe := func(channel string) []string {
		// Match the channel's messages block and extract message names.
		pattern := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(channel+":") + `.*?messages:\n(.*?)\n\n`)
		m := pattern.FindStringSubmatch(specStr)
		if len(m) < 2 {
			return nil
		}
		nameRe := regexp.MustCompile(`(?m)^      (\w+):\n`)
		matches := nameRe.FindAllStringSubmatch(m[1], -1)
		names := make([]string, 0, len(matches))
		for _, match := range matches {
			names = append(names, match[1])
		}
		return names
	}

	for consumer, schemas := range eventschema.ConsumedByConsumer {
		channel, ok := consumerToChannel[consumer]
		if !ok {
			continue
		}
		channelMessages := channelMsgRe(channel)
		for eventType := range schemas {
			found := false
			for _, msg := range channelMessages {
				if msg == eventType {
					found = true
					break
				}
			}
			assert.True(t, found,
				"event type %q in ConsumedByConsumer[%q] has no message entry in asyncapi.yaml's %s channel — add it to keep the contract in sync",
				eventType, consumer, channel)
		}
	}
}
