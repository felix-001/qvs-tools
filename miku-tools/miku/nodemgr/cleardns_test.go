package nodemgr

import (
	"mikutool/config"
	"os"
	"path/filepath"
	"testing"

	commonModel "github.com/qbox/mikud-live/common/model"
)

func TestFilterDnsRecordsOutputs(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "dns.csv")
	output := filepath.Join(dir, "result.csv")
	const records = "RecordId,Value,Type\n1,192.0.2.1,A\n2,192.0.2.2,A\n3,2001:db8::1,AAAA\n4,example.com,CNAME\n5,,A\n"
	if err := os.WriteFile(input, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	node := &commonModel.RtNode{Ips: make([]commonModel.RtIpStatus, 1)}
	node.Id, node.MachineId = "node", "machine"
	node.Ips[0].Ip = "192.0.2.1"
	m := &NodeMgr{
		conf:        &config.Config{F: input, Output: output},
		allNodesMap: map[string]*commonModel.RtNode{"node": node},
	}
	m.FilterDnsRecords()

	for path, want := range map[string]string{
		output: "RecordId,Value,Type,NodeId,MachineId\n1,192.0.2.1,A,node,machine\n",
		filepath.Join(dir, "result_unmatched.csv"): "RecordId,Value,Type\n2,192.0.2.2,A\n3,2001:db8::1,AAAA\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}
