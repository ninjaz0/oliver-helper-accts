package agent

func testRecord(app, phase string) UpdateRecord {
	return UpdateRecord{App: app, Stage: StagePath(app, 701), Kept: StagePath(app, 701), HostPID: 2, HelperPID: 1, FromBuild: 700, Build: 701, Version: "0.7.1", FromVersion: "0.7.0", Nonce: "n", Phase: phase}
}
