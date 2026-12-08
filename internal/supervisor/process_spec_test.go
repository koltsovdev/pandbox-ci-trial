//go:build linux

package supervisor

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessSpecValidation(t *testing.T) {
	spec := ProcessSpec{
		Version: ProcessSpecVersion, ProfileID: ProcessProfileV1, ProfileDigest: strings.Repeat("a", 64),
		Mode: ModeExecution, ResourceID: "execution", OperationFingerprint: strings.Repeat("b", 64),
		Argv: []string{"true"}, Cwd: "/tmp", Environment: []string{
			"HOME=/home/sandbox", "USER=sandbox", "LOGNAME=sandbox", "SHELL=/bin/bash",
			"PATH=/usr/bin:/bin", "XDG_CONFIG_HOME=/home/sandbox/.config",
		}, UID: 1000, GID: 1000, Groups: []uint32{},
	}
	var err error
	spec.Digest, err = spec.computedDigest()
	if err != nil {
		t.Fatal(err)
	}
	if err := spec.Validate(ModeExecution, "execution"); err != nil {
		t.Fatal(err)
	}
	spec.Mode = ModeTerminal
	spec.ResourceID = "terminal"
	spec.Environment = append(spec.Environment, "PANDBOX_CODEX_OBSERVER_PROXY=/tmp/proxy.sock", "PANDBOX_CODEX_OBSERVER_UPSTREAM=/tmp/upstream.sock")
	spec.Digest, err = spec.computedDigest()
	if err != nil {
		t.Fatal(err)
	}
	if err := spec.Validate(ModeTerminal, "terminal"); err != nil {
		t.Fatalf("trusted Codex socket environment was rejected: %v", err)
	}
	spec.Environment = append(spec.Environment, "PANDBOX_UNTRUSTED=value")
	spec.Digest, err = spec.computedDigest()
	if err == nil && spec.Validate(ModeTerminal, "terminal") == nil {
		t.Fatal("unknown PANDBOX environment was accepted")
	}
}

func TestReadProcessSpecRejectsDisconnectedPartialFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "process-spec.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], 128)
		_, _ = connection.Write(append(header[:], []byte(`{"version":1`)...))
		_ = connection.Close()
		_ = listener.Close()
	}()
	if _, err := ReadProcessSpec(path, ModeExecution, "execution"); err == nil {
		t.Fatal("partial process specification was accepted")
	}
	<-done
}

func TestProcessSpecCanonicalJSONFromAgent(t *testing.T) {
	const encoded = `{"version":1,"profile_id":"sandbox-user-v1","profile_digest":"98cdf0ecedb822f89b7c25336cec6f2cc94b0515aceef1cd6cc2619ec01a76ae","mode":"execution","resource_id":"cross-language","operation_fingerprint":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","argv":["env"],"cwd":"/workspace/repo","environment":["CODEX_HOME=/home/sandbox/.codex","CUSTOM=value","EMPTY=","HOME=/home/sandbox","LANG=C.UTF-8","LC_ALL=C.UTF-8","LOGNAME=sandbox","PATH=/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin","SHELL=/bin/bash","USER=sandbox","XDG_CONFIG_HOME=/home/sandbox/.config"],"uid":1000,"gid":1000,"groups":[],"digest":"a909e3887914376fd65641f84f8f5a0d5c1a93c3172e8ae3393f3431472cb581"}`
	var spec ProcessSpec
	if err := json.Unmarshal([]byte(encoded), &spec); err != nil {
		t.Fatal(err)
	}
	if err := spec.Validate(spec.Mode, spec.ResourceID); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSpecDigestUsesExactProducerBytes(t *testing.T) {
	const encoded = "{\"version\":1,\"profile_id\":\"sandbox-user-v1\",\"profile_digest\":\"4b1f854aedba4b879849510ad130a7a1fa08cb45c86e0191c78d6c1a9bc24a57\",\"mode\":\"execution\",\"resource_id\":\"review\",\"operation_fingerprint\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"argv\":[\"printf\",\"%s\",\"before after\"],\"cwd\":\"/workspace/repo\",\"environment\":[\"CODEX_HOME=/home/sandbox/.codex\",\"HOME=/home/sandbox\",\"LANG=C.UTF-8\",\"LC_ALL=C.UTF-8\",\"LOGNAME=sandbox\",\"PATH=/opt/pandbox/tools/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\",\"SHELL=/bin/bash\",\"USER=sandbox\",\"XDG_CONFIG_HOME=/home/sandbox/.config\"],\"uid\":1000,\"gid\":1000,\"groups\":[],\"digest\":\"13efc53d9d7e943a579365b5c8a723d4ef1ec202a537280359abc18e719a9b56\"}"
	var spec ProcessSpec
	if err := json.Unmarshal([]byte(encoded), &spec); err != nil {
		t.Fatal(err)
	}
	if err := spec.Validate(ModeExecution, "review"); err != nil {
		t.Fatalf("valid Node-produced Unicode specification rejected: %v", err)
	}
	roundTrip, err := spec.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(roundTrip) != encoded {
		t.Fatal("process specification bytes changed across the supervisor boundary")
	}
}

func TestTrustedEnvironmentPolicyAcrossJSAndGo(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node is required for cross-language producer test")
	}
	policyJSON, err := os.ReadFile("../processpolicy/trusted-environment.json")
	if err != nil {
		t.Fatal(err)
	}
	var policy map[string]string
	if err := json.Unmarshal(policyJSON, &policy); err != nil {
		t.Fatal(err)
	}
	modes := []Mode{ModeTerminal, ModeExecution, ModeInitializer}
	modesJSON, err := json.Marshal(modes)
	if err != nil {
		t.Fatal(err)
	}
	script := `import {buildProcessSpec, loadProcessProfile, TRUSTED_ENVIRONMENT} from '../../runtime-agent/src/process-spec.mjs';
import {createHash} from 'node:crypto';
const profile=await loadProcessProfile('',{version:1,id:'sandbox-user-v1',user:'sandbox',uid:1000,gid:1000,groups:[],home:'/home/sandbox',shell:'/bin/bash',path:'/opt/pandbox/tools/bin:/usr/bin:/bin',locale:'C.UTF-8',environment:{}});
const rows=[];
for(const mode of JSON.parse(process.argv[1]))for(const name of [...Object.keys(TRUSTED_ENVIRONMENT),'PANDBOX_UNKNOWN']) {
 const input={mode,resourceID:'test',operationFingerprint:'a'.repeat(64),argv:['true'],cwd:'/tmp'};
 let accepted=true;
 try{buildProcessSpec(profile,{...input,trustedEnvironment:{[name]:'secret-value'}})}catch{accepted=false}
 const base=buildProcessSpec(profile,input);
 const spec={...base,environment:[...base.environment,name+'=secret-value'],digest:''};
 spec.digest=createHash('sha256').update(JSON.stringify(spec)).digest('hex');
 rows.push({name,accepted,spec});
}
console.log(JSON.stringify(rows));`
	output, err := exec.Command("node", "--input-type=module", "-e", script, string(modesJSON)).CombinedOutput()
	if err != nil {
		t.Fatalf("JS producer: %s: %v", output, err)
	}
	var rows []struct {
		Name     string
		Accepted bool
		Spec     ProcessSpec
	}
	if err = json.Unmarshal(output, &rows); err != nil {
		t.Fatal(err)
	}
	if expected := len(modes) * (len(policy) + 1); len(rows) != expected {
		t.Fatalf("policy cases: got %d, want %d", len(rows), expected)
	}
	for _, row := range rows {
		err := row.Spec.Validate(row.Spec.Mode, row.Spec.ResourceID)
		if (err == nil) != row.Accepted {
			t.Fatalf("JS/Go disagree for %s/%s: %v", row.Spec.Mode, row.Name, err)
		}
		if err != nil && (strings.Contains(err.Error(), "secret-value") || !strings.Contains(err.Error(), row.Name)) {
			t.Fatalf("unsafe or unhelpful rejection: %v", err)
		}
	}
}
