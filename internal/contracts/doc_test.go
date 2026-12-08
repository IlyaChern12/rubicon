package contracts

import (
	"os"
	"strings"
	"testing"
)

// TestContractsDocInSync checks that docs/contracts.md mentions every name
// fixed in this package, so the document cannot silently drift from code.
func TestContractsDocInSync(t *testing.T) {
	b, err := os.ReadFile("../../docs/contracts.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)

	var want []string
	for _, d := range MetricDescs() {
		name := d.Name
		if len(d.Labels) > 0 {
			name += "{" + strings.Join(d.Labels, ",") + "}"
		}
		want = append(want, "`"+name+"`")
	}
	for _, et := range EventTypes() {
		want = append(want, "`"+string(et)+"`")
	}
	want = append(want,
		GUCClient, GUCEpochs, GUCVia,
		FenceEnterSignature, NextGenerationSignature, FenceEnterQuery, NextGenerationQuery,
		SQLStateSerializationFailure, ErrorMessagePrefix,
		ReasonStaleEpoch, ReasonForeignOwner, ReasonStaleGeneration, ReasonMissingVia, ReasonMissingEpoch, ReasonLockServiceUnavailable,
		"-"+RedisErrorTryAgain, "`"+CmdOther+"`",
		RoleOwner, RoleGateway, RoleControl, RoleExporter, RoleAuditor,
		TableFenceState, TableFenceViolation, TableMeta, TableLockMapping, TableConfigVersion, TableOutboxEvent, SequenceGeneration,
		HolderFieldClient, HolderFieldToken, HolderFieldGeneration, HolderFieldCounter, HolderFieldAcquiredMS, HolderFieldTTLMS,
		"fence:{T}:epoch", "fence:{T}:holder", EnvClientID,
		string(ModeObserve), string(ModeProtect), string(LockStrategyRow), string(LockStrategyAdvisory),
		"api/schemas/event.v1.json",
	)
	for _, w := range want {
		if !strings.Contains(doc, w) {
			t.Errorf("docs/contracts.md does not mention %s", w)
		}
	}
}
