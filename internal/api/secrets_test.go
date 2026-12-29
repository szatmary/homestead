package api

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// distinctive is a secret's value that no answer or error may show.
const distinctive = "zebra-quartz-7731"

// claimFile is a container that takes its claim token from a secret.
const claimFile = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\n"

// sharedFile is a container that takes DB_PASSWORD from the secret shared.
const sharedFile = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=shared,type=env,target=DB_PASSWORD\n"

// plainFile is sharedFile with the variable a plain value.
const plainFile = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nEnvironment=DB_PASSWORD=plain\n"

// secretValue returns the value of the secret name, as the node's KV holds
// it under the value ID the secret's record names, and whether there is
// one.
func (n *fakeNode) secretValue(t *testing.T, name string) (string, bool) {
	t.Helper()
	rec, ok, err := records.Secret(n.st, name)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return "", false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	value, ok := n.kv[rec.GetValueId()]
	if !ok {
		t.Fatalf("the record of %s names the value %s, which the KV lacks", name, rec.GetValueId())
	}
	return string(value), true
}

// setSecret stores value as the secret name, as SecretsService.Set does.
func (n *fakeNode) setSecret(t *testing.T, name, value string) {
	t.Helper()
	if _, err := (secretsService{node: n}).Set(t.Context(), &pb.SecretsServiceSetRequest{Name: name, Value: []byte(value)}); err != nil {
		t.Fatal(err)
	}
}

// createWith creates the container name of file, with values, and returns
// its version.
func createWith(t *testing.T, s workloadsService, name, file string, values map[string][]byte) string {
	t.Helper()
	resp, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource(file), SecretValues: values})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetVersion()
}

// updateWith updates the container name, at version, to source, with
// values, and returns its new version.
func updateWith(t *testing.T, s workloadsService, name, version string, source *pb.WorkloadSource, values map[string][]byte) string {
	t.Helper()
	resp, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: name, Version: version, Source: source, SecretValues: values})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetVersion()
}

// Create stores the container and the value of the secret it names in one
// write. The value lists by name, and the container's views show the
// variable's secret, never its value.
func TestCreateStoresASecretWithTheContainer(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	before := n.writesMade()
	createWith(t, s, "mediaserver", claimFile, map[string][]byte{"mediaserver/CLAIM_TOKEN": []byte("abc")})
	if got := n.writesMade() - before; got != 1 {
		t.Errorf("Create made %d writes, want 1", got)
	}
	if value, ok := n.secretValue(t, "mediaserver/CLAIM_TOKEN"); !ok || value != "abc" {
		t.Errorf("the secret mediaserver/CLAIM_TOKEN = %q, %v; want abc", value, ok)
	}
	names, err := (secretsService{node: n}).ListNames(t.Context(), &pb.SecretsServiceListNamesRequest{})
	if err != nil || !slices.Equal(names.GetNames(), []string{"mediaserver/CLAIM_TOKEN"}) {
		t.Errorf("ListNames = %v, %v; want mediaserver/CLAIM_TOKEN", names.GetNames(), err)
	}

	want := []*pb.WorkloadEnv{{Key: "CLAIM_TOKEN", Secret: "mediaserver/CLAIM_TOKEN"}}
	if env := list(t, s).GetWorkloads()[0].GetFields().GetEnvironment(); !protoSliceEqual(env, want) {
		t.Errorf("List shows the environment %v, want %v", env, want)
	}
	client, _ := serve(t, n)
	stream, err := client.Watch(t.Context(), &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if env := first.GetView().GetWorkloads()[0].GetFields().GetEnvironment(); !protoSliceEqual(env, want) {
		t.Errorf("Watch shows the environment %v, want %v", env, want)
	}
}

// protoSliceEqual reports whether a and b hold equal messages, in order.
func protoSliceEqual[M proto.Message](a, b []M) bool {
	return slices.EqualFunc(a, b, func(x, y M) bool { return proto.Equal(x, y) })
}

// A definition that names a secret which neither exists nor comes with a
// value is refused, and nothing is written.
func TestSaveRefusesAMissingSecret(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "mediaserver", Source: fileSource(claimFile)})
	wantCode(t, "Create naming a missing secret", err, connect.CodeInvalidArgument, "no secret is called mediaserver/CLAIM_TOKEN")
	if got := list(t, s).GetWorkloads(); len(got) != 0 {
		t.Errorf("List = %v, want no container", got)
	}
	version := create(t, s, "mediaserver", plainFile)
	_, err = s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "mediaserver", Version: version, Source: fileSource(claimFile)})
	wantCode(t, "Update naming a missing secret", err, connect.CodeInvalidArgument, "no secret is called mediaserver/CLAIM_TOKEN")
}

// A value comes only for a secret the definition names, which a caller may
// set, and holds 1 to 65536 bytes. Each error names the secret and never
// shows the value, and nothing is written.
func TestSaveRefusesBadSecretValues(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "mediaserver", plainFile)
	n.setSecret(t, "mediaserver/CLAIM_TOKEN", "old")
	big := []byte(distinctive + strings.Repeat("x", records.MaxSecretBytes+1-len(distinctive)))
	for _, tc := range []struct {
		what   string
		values map[string][]byte
		says   string
	}{
		{"a secret the file doesn't name", map[string][]byte{"other": []byte(distinctive)}, "other"},
		{"a cluster's own secret", map[string][]byte{"system/ca-key": []byte(distinctive)}, "system/ca-key"},
		{"a name the rule refuses", map[string][]byte{"a b": []byte(distinctive)}, `"a b"`},
		{"an empty value", map[string][]byte{"mediaserver/CLAIM_TOKEN": nil}, "mediaserver/CLAIM_TOKEN"},
		{"a value of 65537 bytes", map[string][]byte{"mediaserver/CLAIM_TOKEN": big}, "mediaserver/CLAIM_TOKEN"},
	} {
		before := n.writesMade()
		_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "videos", Source: fileSource(claimFile), SecretValues: tc.values})
		wantCode(t, "Create with "+tc.what, err, connect.CodeInvalidArgument, tc.says)
		if err != nil && strings.Contains(err.Error(), distinctive) {
			t.Errorf("Create with %s: the error %q shows the value", tc.what, err)
		}
		_, err = s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "mediaserver", Version: version, Source: fileSource(claimFile), SecretValues: tc.values})
		wantCode(t, "Update with "+tc.what, err, connect.CodeInvalidArgument, tc.says)
		if err != nil && strings.Contains(err.Error(), distinctive) {
			t.Errorf("Update with %s: the error %q shows the value", tc.what, err)
		}
		if got := n.writesMade() - before; got != 0 {
			t.Errorf("with %s, %d writes were made, want none", tc.what, got)
		}
	}
	if value, _ := n.secretValue(t, "mediaserver/CLAIM_TOKEN"); value != "old" {
		t.Errorf("the secret mediaserver/CLAIM_TOKEN = %q, want it unchanged", value)
	}
}

// An Update at a version the container has left writes nothing, its new
// values neither: whether the version is stale as it comes, or goes stale
// before the write.
func TestStaleUpdateWritesNoSecret(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	stale := createWith(t, s, "mediaserver", claimFile, map[string][]byte{"mediaserver/CLAIM_TOKEN": []byte("old")})
	current := updateWith(t, s, "mediaserver", stale, fileSource(claimFile+"# edited\n"), nil)
	values := map[string][]byte{"mediaserver/CLAIM_TOKEN": []byte(distinctive)}
	_, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "mediaserver", Version: stale, Source: fileSource(claimFile), SecretValues: values})
	wantCode(t, "Update at a stale version", err, connect.CodeAborted, "this container changed since you opened it")

	k := store.Key{Kind: store.KindWorkload, ID: "mediaserver"}
	edited, err := records.WorkloadValue("mediaserver", []byte(claimFile+"# edited again\n"), start)
	if err != nil {
		t.Fatal(err)
	}
	racing := &interleavingNode{fakeNode: n, between: func() {
		if _, err := n.st.Put(n.stamp, k, edited, false); err != nil {
			t.Error(err)
		}
	}}
	_, err = workloadsService{node: racing}.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "mediaserver", Version: current, Source: fileSource(claimFile), SecretValues: values})
	wantCode(t, "Update whose container changed before the write", err, connect.CodeAborted, "this container changed since you opened it")
	if value, _ := n.secretValue(t, "mediaserver/CLAIM_TOKEN"); value != "old" {
		t.Errorf("the secret mediaserver/CLAIM_TOKEN = %q, want it unchanged", value)
	}
}

// A new value for a secret that exists replaces it, whichever container
// gives it.
func TestANewValueReplacesTheSecret(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := createWith(t, s, "immich-server", sharedFile, map[string][]byte{"shared": []byte("one")})
	updateWith(t, s, "immich-server", version, fileSource(sharedFile), map[string][]byte{"shared": []byte("two")})
	if value, _ := n.secretValue(t, "shared"); value != "two" {
		t.Errorf("after Update, the secret shared = %q, want two", value)
	}
	createWith(t, s, "immich-db", sharedFile, map[string][]byte{"shared": []byte("three")})
	if value, _ := n.secretValue(t, "shared"); value != "three" {
		t.Errorf("after Create, the secret shared = %q, want three", value)
	}
}

// A secret goes with the write that drops its last use: an Update that
// takes it out of one container keeps it while another names it, and
// deletes it, in the same write, once none does. A secret that no
// container names, set on its own, stays.
func TestUpdateDeletesASecretWithItsLastUse(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	n.setSecret(t, "loose", "kept")
	a := createWith(t, s, "immich-server", sharedFile, map[string][]byte{"shared": []byte("v")})
	b := createWith(t, s, "immich-db", sharedFile, nil)

	updateWith(t, s, "immich-server", a, fileSource(plainFile), nil)
	if _, ok := n.secretValue(t, "shared"); !ok {
		t.Fatal("the secret shared is gone while immich-db names it")
	}

	// Given as a plain value: the variable is no secret's any more.
	fields := &pb.WorkloadFields{Image: "docker.io/library/busybox:1.37", AllNodes: true, Environment: []*pb.WorkloadEnv{{Key: "DB_PASSWORD", Value: "plain"}}}
	before := n.writesMade()
	updateWith(t, s, "immich-db", b, fieldsSource(fields), nil)
	if got := n.writesMade() - before; got != 1 {
		t.Errorf("the Update made %d writes, want 1", got)
	}
	if _, ok := n.secretValue(t, "shared"); ok {
		t.Error("the secret shared stays once no container names it")
	}
	if value, ok := n.secretValue(t, "loose"); !ok || value != "kept" {
		t.Errorf("the secret loose = %q, %v; want it kept, as no Update named it", value, ok)
	}
}

// A container's secret value holds up to 64 KiB, whether a variable or a
// file takes it, so that a file such as a JSON of keys fits: a value of
// 65536 bytes is stored, and one of 65537 refused, naming its size and the
// cap.
func TestCheckNewValueCaps(t *testing.T) {
	def := quadlet.Definition{Secrets: []quadlet.SecretUse{{Name: "app1/etc/app/key", Type: quadlet.SecretMount, Target: "/etc/app/key", Mode: 0o400}}}
	if err := checkNewValue(def, "app1/etc/app/key", make([]byte, 65536)); err != nil {
		t.Errorf("checkNewValue of 65536 bytes = %v, want nil", err)
	}
	err := checkNewValue(def, "app1/etc/app/key", make([]byte, 65537))
	wantCode(t, "checkNewValue of 65537 bytes", err, connect.CodeInvalidArgument, "65537 bytes, more than the 65536")

	n := newFakeNode(t)
	value := bytes.Repeat([]byte("k"), 65536)
	createWith(t, n.service(t), "app1", keyFile, map[string][]byte{"app1/etc/app/key": value})
	if got, ok := n.secretValue(t, "app1/etc/app/key"); !ok || got != string(value) {
		t.Errorf("the secret app1/etc/app/key holds %d bytes, %v; want the 65536 given", len(got), ok)
	}
}

// keyFile is a container that takes a key from a secret, as a file.
const keyFile = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n"

// One secret named by a variable line and a file line of a container is one
// value: an Update that drops the file line, while the variable still names
// the secret, deletes nothing.
func TestSaveKeepsASecretStillNamedByAVariable(t *testing.T) {
	const variable = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=team/app,type=env,target=TOKEN\n"
	const both = variable + "Secret=team/app,type=mount,target=/etc/app/key,mode=0400\n"
	n := newFakeNode(t)
	s := n.service(t)
	version := createWith(t, s, "app1", both, map[string][]byte{"team/app": []byte("v")})
	updateWith(t, s, "app1", version, fileSource(variable), nil)
	if value, ok := n.secretValue(t, "team/app"); !ok || value != "v" {
		t.Errorf("the secret team/app = %q, %v; want it kept, as the variable still names it", value, ok)
	}
}

// The calls on fields carry a secret file row's path, name and mode both ways.
func TestFieldsConversionCarriesSecretFiles(t *testing.T) {
	s := newFakeNode(t).service(t)
	files := []*pb.WorkloadSecretFile{
		{Path: "/etc/app/key", Secret: "app1/etc/app/key", Mode: 0o600},
		{Path: "/run/secrets/token", Secret: "team/app", Mode: 0o400},
	}
	f := &pb.WorkloadFields{Image: "r.io/x", AllNodes: true, SecretFiles: files}
	made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil || !strings.Contains(made.GetFile(), "\nSecret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0600\n") {
		t.Fatalf("FileFromFields = %v, %v; want the Secret= line", made, err)
	}
	read, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: made.GetFile()})
	if err != nil || !protoSliceEqual(read.GetFields().GetSecretFiles(), files) {
		t.Errorf("FieldsFromFile = %v, %v; want the rows %v", read.GetFields().GetSecretFiles(), err, files)
	}
}

// The calls on fields carry a secret row's name, and never a value: a row with
// one is a problem that does not show it.
func TestFormCallsCarrySecretNames(t *testing.T) {
	s := newFakeNode(t).service(t)
	f := &pb.WorkloadFields{Image: "r.io/x", AllNodes: true, Environment: []*pb.WorkloadEnv{{Key: "CLAIM_TOKEN", Secret: "mediaserver/CLAIM_TOKEN"}}}
	made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil || !strings.Contains(made.GetFile(), "\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\n") {
		t.Fatalf("FileFromFields = %v, %v; want the Secret= line", made, err)
	}
	read, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: made.GetFile()})
	if err != nil || !protoSliceEqual(read.GetFields().GetEnvironment(), f.GetEnvironment()) {
		t.Errorf("FieldsFromFile = %v, %v; want the row %v", read.GetFields().GetEnvironment(), err, f.GetEnvironment())
	}

	f.Environment[0].Value = distinctive
	made, err = s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil || len(made.GetProblems()) != 1 || !strings.Contains(made.GetProblems()[0].GetMessage(), "a secret's value goes in secret_values") || strings.Contains(made.String(), distinctive) {
		t.Errorf("FileFromFields of a secret row with a value = %v, %v; want the problem, without the value", made, err)
	}
}

// A pasted Podman file whose Secret= has no type, Podman's default of a
// file at a path Homestead would choose, is refused with the reason, not
// read as a variable or a file.
func TestFieldsFromFileRefusesASecretWithNoType(t *testing.T) {
	s := newFakeNode(t).service(t)
	read, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: "[Container]\nImage=docker.io/library/busybox:1.37\nSecret=foo\n"})
	if err != nil || len(read.GetProblems()) != 1 || !strings.Contains(read.GetProblems()[0].GetMessage(), "Secret= needs a type") || read.GetFields() != nil {
		t.Errorf("FieldsFromFile with Secret=foo = %v, %v; want the problem Secret= needs a type, and no fields", read, err)
	}
}

// Remove with delete_data deletes the secrets only the container names, in
// the write that removes it; a secret another container names stays.
// Without delete_data every secret stays, as the container's folders do.
func TestRemoveDeletesTheSecretsOnlyItNamed(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	both := claimFile + "Secret=shared,type=env,target=DB_PASSWORD\n"
	createWith(t, s, "mediaserver", both, map[string][]byte{"mediaserver/CLAIM_TOKEN": []byte("a"), "shared": []byte("b")})
	createWith(t, s, "immich-server", sharedFile, nil)
	createWith(t, s, "videos", "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=mediaserver/TOKEN,type=env,target=TOKEN\n", map[string][]byte{"mediaserver/TOKEN": []byte("c")})

	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "videos"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.secretValue(t, "mediaserver/TOKEN"); !ok {
		t.Error("Remove without delete_data deleted the secret mediaserver/TOKEN")
	}

	before := n.writesMade()
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "mediaserver", DeleteData: true}); err != nil {
		t.Fatal(err)
	}
	// One write marks the folders for deletion, and one removes the
	// container with its secret.
	if got := n.writesMade() - before; got != 2 {
		t.Errorf("Remove with delete_data made %d writes, want 2", got)
	}
	if _, ok := n.secretValue(t, "mediaserver/CLAIM_TOKEN"); ok {
		t.Error("Remove with delete_data kept the secret only mediaserver named")
	}
	if value, ok := n.secretValue(t, "shared"); !ok || value != "b" {
		t.Errorf("the secret shared = %q, %v; want it kept, as immich-server names it", value, ok)
	}
}

// SecretsService.Delete refuses a secret a container names, and says which,
// as it finds them under the write lock: here a container that names it is
// saved after Delete is called.
func TestDeleteRefusesASecretInUse(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	createWith(t, s, "immich-server", sharedFile, map[string][]byte{"shared": []byte("v")})
	createWith(t, s, "immich-db", sharedFile, nil)
	secretsSvc := secretsService{node: n}
	_, err := secretsSvc.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "shared"})
	wantCode(t, "Delete of a secret two containers name", err, connect.CodeFailedPrecondition, "used by immich-db, immich-server")

	n.setSecret(t, "loose", "v")
	value, err := records.WorkloadValue("mediaserver", []byte(strings.Replace(sharedFile, "shared", "loose", 1)), start)
	if err != nil {
		t.Fatal(err)
	}
	racing := &interleavingNode{fakeNode: n, between: func() {
		if _, err := n.st.Put(n.stamp, store.Key{Kind: store.KindWorkload, ID: "mediaserver"}, value, false); err != nil {
			t.Error(err)
		}
	}}
	_, err = secretsService{node: racing}.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"})
	wantCode(t, "Delete of a secret a container named meanwhile", err, connect.CodeFailedPrecondition, "used by mediaserver")
	if _, ok := n.secretValue(t, "loose"); !ok {
		t.Error("the secret loose is gone, though mediaserver names it")
	}

	if _, err := (workloadsService{node: n}).Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "mediaserver"}); err != nil {
		t.Fatal(err)
	}
	if _, err := secretsSvc.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"}); err != nil {
		t.Errorf("Delete of a secret no container names = %v", err)
	}
	_, err = secretsSvc.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"})
	wantCode(t, "Delete of a secret deleted", err, connect.CodeNotFound, "loose")
}

// SecretsService.Set refuses a value that is empty or over 65536 bytes, as
// Create and Update do, naming the secret, and writes nothing: the secret
// keeps the value it held.
func TestSetRefusesBadValues(t *testing.T) {
	n := newFakeNode(t)
	n.setSecret(t, "app/password", "old")
	big := []byte(distinctive + strings.Repeat("x", records.MaxSecretBytes+1-len(distinctive)))
	for what, value := range map[string][]byte{
		"an empty value":         nil,
		"a value of 65537 bytes": big,
	} {
		before := n.writesMade()
		_, err := (secretsService{node: n}).Set(t.Context(), &pb.SecretsServiceSetRequest{Name: "app/password", Value: value})
		wantCode(t, "Set of "+what, err, connect.CodeInvalidArgument, "the value of app/password is")
		if err != nil && strings.Contains(err.Error(), distinctive) {
			t.Errorf("Set of %s: the error %q shows the value", what, err)
		}
		if got := n.writesMade() - before; got != 0 {
			t.Errorf("Set of %s made %d writes, want none", what, got)
		}
	}
	if value, _ := n.secretValue(t, "app/password"); value != "old" {
		t.Errorf("the secret app/password = %q, want it unchanged", value)
	}
}

// Set has the node put the value in the KV, and only then writes the
// secret's record, which names it.
func TestSetPutsTheValueBeforeTheRecord(t *testing.T) {
	n := newFakeNode(t)
	n.setSecret(t, "app1/DB_PASSWORD", "hunter2")
	want := []string{"put app1/DB_PASSWORD", "write secret/app1/DB_PASSWORD"}
	if got := n.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("Set made %q, want %q", got, want)
	}
	if value, ok := n.secretValue(t, "app1/DB_PASSWORD"); !ok || value != "hunter2" {
		t.Errorf("the secret app1/DB_PASSWORD = %q, %v; want hunter2", value, ok)
	}
}

// A Set while the KV can't be reached fails Unavailable, saying so, and
// writes no record: no record names a value the KV lacks, and the secret
// keeps the value it held.
func TestSetFailsWhenTheKVIsAway(t *testing.T) {
	n := newFakeNode(t)
	n.setSecret(t, "app1/DB_PASSWORD", "old")
	n.takeEvents()
	n.setKVAway(true)
	_, err := (secretsService{node: n}).Set(t.Context(), &pb.SecretsServiceSetRequest{Name: "app1/DB_PASSWORD", Value: []byte("new")})
	wantCode(t, "Set while the KV is away", err, connect.CodeUnavailable, "the secret store can't be reached now")
	if got := n.takeEvents(); len(got) != 0 {
		t.Errorf("Set while the KV is away made %q, want nothing", got)
	}
	n.setKVAway(false)
	if value, _ := n.secretValue(t, "app1/DB_PASSWORD"); value != "old" {
		t.Errorf("the secret app1/DB_PASSWORD = %q, want it unchanged", value)
	}
}

// app1File is a container that takes DB_PASSWORD and API_KEY from secrets.
const app1File = "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=app1/DB_PASSWORD,type=env,target=DB_PASSWORD\nSecret=app1/API_KEY,type=env,target=API_KEY\n"

// A Create or Update with values has the node put each in the KV, in order
// of name, and only then writes the container with the records that name
// them, in one write.
func TestCreateAndUpdatePutTheValuesBeforeTheRecords(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	values := map[string][]byte{"app1/DB_PASSWORD": []byte("one"), "app1/API_KEY": []byte("two")}
	version := createWith(t, s, "app1", app1File, values)
	want := []string{"put app1/API_KEY", "put app1/DB_PASSWORD", "write secret/app1/API_KEY secret/app1/DB_PASSWORD workload/app1"}
	if got := n.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("Create made %q, want %q", got, want)
	}

	updateWith(t, s, "app1", version, fileSource(app1File), map[string][]byte{"app1/DB_PASSWORD": []byte("three")})
	want = []string{"put app1/DB_PASSWORD", "write secret/app1/DB_PASSWORD workload/app1"}
	if got := n.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("Update made %q, want %q", got, want)
	}
	for name, value := range map[string]string{"app1/DB_PASSWORD": "three", "app1/API_KEY": "two"} {
		if got, ok := n.secretValue(t, name); !ok || got != value {
			t.Errorf("the secret %s = %q, %v; want %s", name, got, ok, value)
		}
	}
}

// A Create or Update with values while the KV can't be reached fails
// Unavailable, saying so, and writes nothing: neither the container nor a
// record of a value.
func TestCreateAndUpdateFailWhenTheKVIsAway(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := createWith(t, s, "app1", app1File, map[string][]byte{"app1/DB_PASSWORD": []byte("old"), "app1/API_KEY": []byte("old")})
	n.takeEvents()
	n.setKVAway(true)
	values := map[string][]byte{"app1/DB_PASSWORD": []byte("new")}
	_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "app2", Source: fileSource(app1File), SecretValues: values})
	wantCode(t, "Create while the KV is away", err, connect.CodeUnavailable, "the secret store can't be reached now")
	_, err = s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "app1", Version: version, Source: fileSource(app1File + "# edited\n"), SecretValues: values})
	wantCode(t, "Update while the KV is away", err, connect.CodeUnavailable, "the secret store can't be reached now")
	if got := n.takeEvents(); len(got) != 0 {
		t.Errorf("Create and Update while the KV is away made %q, want nothing", got)
	}
	n.setKVAway(false)
	if got := list(t, s).GetWorkloads(); len(got) != 1 || got[0].GetVersion() != version {
		t.Errorf("List = %v, want app1 alone, at the version it had", got)
	}
	if value, _ := n.secretValue(t, "app1/DB_PASSWORD"); value != "old" {
		t.Errorf("the secret app1/DB_PASSWORD = %q, want it unchanged", value)
	}
}

// A Create of a name in use is AlreadyExists before the node puts any value
// in the KV: it puts nothing, and says so while the KV is away too.
func TestCreateOfANameInUsePutsNoValue(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	createWith(t, s, "app1", app1File, map[string][]byte{"app1/DB_PASSWORD": []byte("old"), "app1/API_KEY": []byte("old")})
	n.takeEvents()
	values := map[string][]byte{"app1/DB_PASSWORD": []byte("new")}
	for what, away := range map[string]bool{"Create of a name in use": false, "Create of a name in use while the KV is away": true} {
		n.setKVAway(away)
		_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "app1", Source: fileSource(app1File), SecretValues: values})
		wantCode(t, what, err, connect.CodeAlreadyExists, "a container called app1 exists")
		if got := n.takeEvents(); len(got) != 0 {
			t.Errorf("%s made %q, want nothing", what, got)
		}
	}
	n.setKVAway(false)
	if value, _ := n.secretValue(t, "app1/DB_PASSWORD"); value != "old" {
		t.Errorf("the secret app1/DB_PASSWORD = %q, want it unchanged", value)
	}
}
