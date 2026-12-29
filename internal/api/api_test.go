package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/transport"
)

// Every call that public.proto defines has a policy, the one its comment
// states, and no policy names a call it does not define.
func TestEveryProcedureHasAPolicy(t *testing.T) {
	read, write := Policy{Access: AccessRead}, Policy{Access: AccessWrite, Mutates: true}
	want := map[string]Policy{
		"/homestead.v1.SetupService/Status":             {Access: AccessNone},
		"/homestead.v1.SetupService/Complete":           {Access: AccessNone, Mutates: true},
		"/homestead.v1.AuthService/Login":               {Access: AccessNone, Mutates: true},
		"/homestead.v1.AuthService/Logout":              {Access: AccessSession, Mutates: true},
		"/homestead.v1.AuthService/ChangePassword":      {Access: AccessSession, Mutates: true},
		"/homestead.v1.TokenService/Create":             {Access: AccessWrite, Mutates: true, MakesToken: true},
		"/homestead.v1.TokenService/List":               read,
		"/homestead.v1.TokenService/Revoke":             write,
		"/homestead.v1.SettingsService/Get":             read,
		"/homestead.v1.SettingsService/Set":             write,
		"/homestead.v1.SSHKeyService/Add":               {Access: AccessWrite, Mutates: true, MakesToken: true},
		"/homestead.v1.SSHKeyService/List":              read,
		"/homestead.v1.SSHKeyService/Remove":            write,
		"/homestead.v1.ClusterService/Info":             {Access: AccessNone},
		"/homestead.v1.NodesService/List":               read,
		"/homestead.v1.NodesService/Get":                read,
		"/homestead.v1.NodesService/Watch":              read,
		"/homestead.v1.NodesService/History":            read,
		"/homestead.v1.NodesService/Approve":            write,
		"/homestead.v1.NodesService/Reject":             write,
		"/homestead.v1.NodesService/Remove":             write,
		"/homestead.v1.NodesService/Update":             write,
		"/homestead.v1.NodesService/ShareDevice":        write,
		"/homestead.v1.NodesService/UnshareDevice":      write,
		"/homestead.v1.SecretsService/Set":              write,
		"/homestead.v1.SecretsService/Delete":           write,
		"/homestead.v1.SecretsService/ListNames":        read,
		"/homestead.v1.NetworkFoldersService/Save":      write,
		"/homestead.v1.NetworkFoldersService/Update":    write,
		"/homestead.v1.NetworkFoldersService/Remove":    write,
		"/homestead.v1.NetworkFoldersService/Browse":    {Access: AccessWrite},
		"/homestead.v1.ImagesService/List":              read,
		"/homestead.v1.ImagesService/Remove":            {Access: AccessWrite},
		"/homestead.v1.ImagesService/Check":             {Access: AccessRead, Mutates: true},
		"/homestead.v1.ImagesService/ListOld":           {Access: AccessRead, Mutates: true},
		"/homestead.v1.ImagesService/RemoveOld":         write,
		"/homestead.v1.ImagesService/RemoveOldTags":     write,
		"/homestead.v1.RecipesService/List":             {Access: AccessRead, Mutates: true},
		"/homestead.v1.RecipesService/Files":            read,
		"/homestead.v1.RecipesService/File":             read,
		"/homestead.v1.RecipesService/Commits":          read,
		"/homestead.v1.RecipesService/Log":              {Access: AccessRead, Mutates: true},
		"/homestead.v1.RecipesService/Build":            write,
		"/homestead.v1.RecipesService/SetSource":        write,
		"/homestead.v1.RecipesService/Cancel":           write,
		"/homestead.v1.RecipesService/Delete":           write,
		"/homestead.v1.RecipesService/Deploy":           write,
		"/homestead.v1.WorkloadsService/Create":         write,
		"/homestead.v1.WorkloadsService/Update":         write,
		"/homestead.v1.WorkloadsService/Remove":         write,
		"/homestead.v1.WorkloadsService/Move":           write,
		"/homestead.v1.WorkloadsService/Stop":           write,
		"/homestead.v1.WorkloadsService/Start":          write,
		"/homestead.v1.WorkloadsService/Restart":        write,
		"/homestead.v1.WorkloadsService/UpdateImage":    write,
		"/homestead.v1.WorkloadsService/GoBack":         write,
		"/homestead.v1.WorkloadsService/FieldsFromFile": read,
		"/homestead.v1.WorkloadsService/FileFromFields": read,
		"/homestead.v1.WorkloadsService/ImageFolders":   {Access: AccessWrite},
		"/homestead.v1.WorkloadsService/List":           {Access: AccessRead, LeaderKnows: true},
		"/homestead.v1.WorkloadsService/Watch":          {Access: AccessRead, LeaderKnows: true},
		"/homestead.v1.WorkloadsService/Logs":           read,
	}
	defined := map[string]bool{}
	services := pb.File_homestead_v1_public_proto.Services()
	for i := range services.Len() {
		service := services.Get(i)
		methods := service.Methods()
		for j := range methods.Len() {
			procedure := "/" + string(service.FullName()) + "/" + string(methods.Get(j).Name())
			defined[procedure] = true
			got, ok := Policies[procedure]
			switch {
			case !ok:
				t.Errorf("%s has no policy", procedure)
			case got != want[procedure]:
				t.Errorf("the policy of %s = %+v, want %+v", procedure, got, want[procedure])
			}
		}
	}
	for procedure := range Policies {
		if !defined[procedure] {
			t.Errorf("Policies holds %s, which public.proto does not define", procedure)
		}
	}
	if len(defined) != len(want) {
		t.Errorf("public.proto defines %d calls, and this test expects %d: update the test's table", len(defined), len(want))
	}
}

// Mount panics, naming the field, if a field of Errors is nil, and accepts
// them all set.
func TestMountRefusesAnUnsetError(t *testing.T) {
	set := Errors{}
	fields := reflect.ValueOf(&set).Elem()
	for i := range fields.NumField() {
		fields.Field(i).Set(reflect.ValueOf(errors.New("the error " + fields.Type().Field(i).Name + " stands for")))
	}
	set.mustBeSet()
	for i := range fields.NumField() {
		name := fields.Type().Field(i).Name
		unset := set
		reflect.ValueOf(&unset).Elem().Field(i).SetZero()
		func() {
			defer func() {
				if got, want := recover(), "api: Errors."+name+" is nil"; got != want {
					t.Errorf("Mount with Errors.%s nil panics with %v, want %q", name, got, want)
				}
			}()
			Mount(http.NewServeMux(), Config{Errors: unset})
		}()
	}
}

// leaderAt is a Cluster that does not lead, and forwards to a leader at an
// address an http.Client reaches.
type leaderAt struct {
	holds  bool
	client *http.Client
	url    string
}

func (l leaderAt) HoldsStore() bool { return l.holds }
func (l leaderAt) IsLeader() bool   { return false }
func (l leaderAt) LeaderClient() (*http.Client, string, bool) {
	return l.client, l.url, true
}

// A worker forwards a call to the leader as it came, the caller's cookie and
// token included, with the caller's address in ForwardedForHeader, in place
// of any the caller sent; and the leader's response comes back without
// transport.RefusalHeader, which is between the two nodes alone.
func TestForwarderForwardsTheCallAsItCame(t *testing.T) {
	var got *http.Request
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set(transport.RefusalHeader, "not-member")
		w.Header().Set("Set-Cookie", "homestead_session=new")
		io.WriteString(w, "the leader's answer")
	}))
	t.Cleanup(leader.Close)
	worker := Forwarder(leaderAt{client: leader.Client(), url: leader.URL}, slog.New(slog.DiscardHandler), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a worker served a call itself")
	}))

	req := httptest.NewRequest(http.MethodPost, pbconnect.NodesServiceListProcedure, nil)
	req.RemoteAddr = "192.0.2.7:40000"
	req.Header.Set("Cookie", "homestead_session=old")
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set(ForwardedForHeader, "203.0.113.9")
	resp := httptest.NewRecorder()
	worker.ServeHTTP(resp, req)

	if got == nil {
		t.Fatal("the call did not reach the leader")
	}
	if got.URL.Path != pbconnect.NodesServiceListProcedure || got.Header.Get("Cookie") != "homestead_session=old" || got.Header.Get("Authorization") != "Bearer token" {
		t.Errorf("the leader got %s with Cookie %q and Authorization %q; want the call as it came", got.URL.Path, got.Header.Get("Cookie"), got.Header.Get("Authorization"))
	}
	if v := got.Header.Values(ForwardedForHeader); len(v) != 1 || v[0] != "192.0.2.7" {
		t.Errorf("the leader got %s %q, want only the caller's address, 192.0.2.7", ForwardedForHeader, v)
	}
	if resp.Body.String() != "the leader's answer" || resp.Header().Get("Set-Cookie") != "homestead_session=new" {
		t.Errorf("the caller got %q with Set-Cookie %q; want the leader's answer", resp.Body.String(), resp.Header().Get("Set-Cookie"))
	}
	if v := resp.Header().Values(transport.RefusalHeader); len(v) != 0 {
		t.Errorf("the caller got %s %q, which is the forwarding node's alone", transport.RefusalHeader, v)
	}
}

// A call that cannot be forwarded is Unavailable, with a message that names
// neither the leader nor what failed: the forwarding node logs both.
func TestForwardFailureIsLoggedNotTold(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close() // nothing listens at its address now
	host := strings.TrimPrefix(gone.URL, "http://")
	var logged bytes.Buffer
	worker := Forwarder(leaderAt{client: gone.Client(), url: gone.URL}, slog.New(slog.NewTextHandler(&logged, nil)), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a worker served a call itself")
	}))

	req := httptest.NewRequest(http.MethodPost, pbconnect.NodesServiceListProcedure, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.7:40000"
	resp := httptest.NewRecorder()
	worker.ServeHTTP(resp, req)

	if body := resp.Body.String(); resp.Code != http.StatusServiceUnavailable || !strings.Contains(body, notForwarded) || strings.Contains(body, host) {
		t.Errorf("the caller got %d %q; want Unavailable, saying only %q", resp.Code, body, notForwarded)
	}
	if line := logged.String(); !strings.Contains(line, "level=WARN") || !strings.Contains(line, pbconnect.NodesServiceListProcedure) || !strings.Contains(line, "connection refused") {
		t.Errorf("the node logged %q; want a warning naming the call, with the error", line)
	}
}

// A node that holds a store and does not lead forwards only the calls that
// write.
func TestStoreHolderForwardsOnlyWrites(t *testing.T) {
	forwarded := 0
	leader := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded++ }))
	t.Cleanup(leader.Close)
	served := 0
	node := Forwarder(leaderAt{holds: true, client: leader.Client(), url: leader.URL}, slog.New(slog.DiscardHandler), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
	for _, procedure := range []string{pbconnect.NodesServiceListProcedure, pbconnect.NodesServiceApproveProcedure} {
		req := httptest.NewRequest(http.MethodPost, procedure, nil)
		req.RemoteAddr = "192.0.2.7:40000"
		node.ServeHTTP(httptest.NewRecorder(), req)
	}
	if served != 1 || forwarded != 1 {
		t.Fatalf("of a read and a write, the node served %d and forwarded %d; want one each", served, forwarded)
	}
}

// A node that doesn't lead forwards a call the leader knows more of while it
// knows the leader, and serves it itself otherwise; the leader serves it.
func TestTheLeaderAnswersWhatItKnowsMoreOf(t *testing.T) {
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "the leader's") }))
	t.Cleanup(leader.Close)
	known := leaderAt{holds: true, client: leader.Client(), url: leader.URL}
	for what, c := range map[string]struct {
		cluster Cluster
		want    string
	}{
		"a follower":                    {known, "the leader's"},
		"a follower that knows no lead": {noLeader{known}, "its own"},
		"the leader":                    {leads{known}, "its own"},
	} {
		node := Forwarder(c.cluster, slog.New(slog.DiscardHandler), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "its own") }))
		for _, procedure := range []string{pbconnect.WorkloadsServiceListProcedure, pbconnect.WorkloadsServiceWatchProcedure} {
			req := httptest.NewRequest(http.MethodPost, procedure, nil)
			req.RemoteAddr = "192.0.2.7:40000"
			resp := httptest.NewRecorder()
			node.ServeHTTP(resp, req)
			if got := resp.Body.String(); got != c.want {
				t.Errorf("%s answers %s with %s answer, want %s", what, procedure, got, c.want)
			}
		}
	}
}

// noLeader is a node that knows no leader, and leads is the leader.
type (
	noLeader struct{ leaderAt }
	leads    struct{ leaderAt }
)

func (noLeader) LeaderClient() (*http.Client, string, bool) { return nil, "", false }
func (leads) IsLeader() bool                                { return true }
func (leads) LeaderClient() (*http.Client, string, bool)    { return nil, "", false }

// The address a caller's attempts are counted by is its IP address without
// the port: an IPv4 address as it is, and an IPv6 address as its /64, which
// one household's devices share.
func TestCallerAddressGroupsIPv6By64(t *testing.T) {
	for raw, want := range map[string]string{
		"192.0.2.7":            "192.0.2.7",
		"::ffff:192.0.2.7":     "192.0.2.7",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
	} {
		got, err := callerAddr(withCaller(context.Background(), raw))
		if err != nil || got != want {
			t.Errorf("the address of caller %s = %q, %v; want %q", raw, got, err, want)
		}
	}
	if got, err := callerAddr(withCaller(context.Background(), "node1.test")); err == nil {
		t.Errorf("the address of caller node1.test = %q, want an error: it is not an IP address", got)
	}
	if got, err := callerAddr(context.Background()); err == nil {
		t.Errorf("the address of a call that was not served behind Forwarder = %q, want an error", got)
	}
}

// One change of the cluster brings its events in the order public.proto
// states: node events; then leader_id, skew and missing_data_key events; then
// node_left_id events. A node that changed only in its usage gets a usage
// event, last; one sent whole gets none; and one that changed only in its
// last_heard and reported_time gets no event.
func TestWatchEventsComeInOrder(t *testing.T) {
	at := func(sec int64) *timestamppb.Timestamp { return &timestamppb.Timestamp{Seconds: sec} }
	node := func(id string, leader bool, heard int64, cpu float64) *pb.Node {
		return &pb.Node{
			Id: id, State: pb.NodeState_NODE_STATE_APPROVED, Connected: true, Leader: leader,
			LastHeard: at(heard), ReportedTime: at(heard),
			Usage: &pb.NodeUsage{At: at(0), CpuPercent: cpu, Gpu: gpuOf(nodeinfo.GPUUsage{})},
		}
	}
	old := clusterView{
		nodes:  []*pb.Node{node("a", true, 1, 5), node("b", false, 1, 5), node("c", false, 1, 5), node("d", false, 1, 5), node("e", false, 1, 5)},
		leader: "a",
	}
	pair := &pb.SkewedPair{NodeAId: "d", NodeBId: "e"}
	next := clusterView{
		nodes:   []*pb.Node{node("a", false, 2, 5), node("b", true, 2, 7), node("d", false, 1, 9), node("e", false, 2, 5)},
		leader:  "b",
		skewed:  []*pb.SkewedPair{pair},
		missing: []string{"e"},
	}
	want := []*pb.NodesServiceWatchResponse{
		{Event: &pb.NodesServiceWatchResponse_Node{Node: next.nodes[0]}},
		{Event: &pb.NodesServiceWatchResponse_Node{Node: next.nodes[1]}},
		{Event: &pb.NodesServiceWatchResponse_LeaderId{LeaderId: "b"}},
		{Event: &pb.NodesServiceWatchResponse_Skew{Skew: &pb.SkewChange{Pairs: []*pb.SkewedPair{pair}}}},
		{Event: &pb.NodesServiceWatchResponse_MissingDataKey{MissingDataKey: &pb.MissingDataKeyChange{NodeIds: []string{"e"}}}},
		{Event: &pb.NodesServiceWatchResponse_NodeLeftId{NodeLeftId: "c"}},
		{Event: &pb.NodesServiceWatchResponse_Usage{Usage: &pb.UsageChange{NodeId: "d", Usage: next.nodes[2].GetUsage(), ReportedTime: at(1)}}},
	}
	got := changes(old, next)
	if !slices.EqualFunc(got, want, func(a, b *pb.NodesServiceWatchResponse) bool { return proto.Equal(a, b) }) {
		t.Fatalf("the events =\n%v\nwant\n%v", got, want)
	}
	if got := changes(next, next); len(got) != 0 {
		t.Errorf("no change brings the events %v, want none", got)
	}
}

// A disk the sample could not read is unavailable, a value of its own,
// never a reading of zero; the others are measured.
func TestUsageOfReportsAnUnavailableDisk(t *testing.T) {
	got := usageOf(nodeinfo.Usage{Disks: []nodeinfo.DiskUsage{{Mount: "/", Available: true, Used: 1, Total: 2}, {Mount: "/data"}}})
	want := []*pb.NodeDiskUsage{
		{Mount: "/", Reading: &pb.NodeDiskUsage_Measured{Measured: &pb.DiskMeasurement{UsedBytes: 1, TotalBytes: 2}}},
		{Mount: "/data", Reading: &pb.NodeDiskUsage_Unavailable{Unavailable: &emptypb.Empty{}}},
	}
	if !slices.EqualFunc(got.GetDisks(), want, func(a, b *pb.NodeDiskUsage) bool { return proto.Equal(a, b) }) {
		t.Fatalf("disks = %v, want %v", got.GetDisks(), want)
	}
}

// Every reading a node may lack is carried when it has it, and left absent,
// never zero, when it does not.
func TestSampleOfKeepsAbsentReadingsAbsent(t *testing.T) {
	at := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	none := &pb.NodeUsage{At: timestamppb.New(at), Gpu: gpuOf(nodeinfo.GPUUsage{})}
	if got := sampleOf(nodeinfo.Sample{Usage: nodeinfo.Usage{At: at}}); !proto.Equal(got, none) {
		t.Errorf("a sample without the readings = %v, want %v", got, none)
	}
	got := sampleOf(nodeinfo.Sample{
		Usage: nodeinfo.Usage{
			At:    at,
			Disks: []nodeinfo.DiskUsage{{Mount: "/pool1", Available: true, Used: 1, Total: 3}, {Mount: "/pool2"}},
		},
		Details: nodeinfo.Details{
			MemCache:    new(uint64(5)),
			MemZFSCache: new(uint64(0)),
			Sensors: nodeinfo.Sensors{
				CPUCelsius: new(47.5), GPUCelsius: new(41.0), FanRPM: []uint32{0},
				Drives: []nodeinfo.DriveTemperature{{Name: "sda", Celsius: 32}},
			},
			Pools:            []nodeinfo.Pool{{Name: "pool1", Size: new(uint64(9)), Allocated: new(uint64(0)), Health: "DEGRADED"}, {Name: "pool2", Health: "FAULTED"}},
			PoolsUnavailable: true,
			DiskDetails:      map[string]nodeinfo.DiskDetails{"/pool1": {Free: new(uint64(1)), Pool: "pool1"}, "/pool2": {Pool: "pool2"}},
		},
	})
	want := &pb.NodeUsage{
		At: timestamppb.New(at), Gpu: gpuOf(nodeinfo.GPUUsage{}),
		Disks: []*pb.NodeDiskUsage{{Mount: "/pool1", ZfsPool: "pool1", Reading: &pb.NodeDiskUsage_Measured{
			Measured: &pb.DiskMeasurement{UsedBytes: 1, TotalBytes: 3, FreeBytes: new(uint64(1))},
		}}, {Mount: "/pool2", ZfsPool: "pool2", Reading: &pb.NodeDiskUsage_Unavailable{Unavailable: &emptypb.Empty{}}}},
		MemCacheBytes: new(uint64(5)), MemZfsCacheBytes: new(uint64(0)),
		CpuCelsius: new(47.5), GpuCelsius: new(41.0), FanRpm: []uint32{0},
		Drives:              []*pb.DriveTemperature{{Name: "sda", Celsius: 32}},
		ZfsPools:            []*pb.ZfsPool{{Name: "pool1", SizeBytes: new(uint64(9)), AllocatedBytes: new(uint64(0)), Health: "DEGRADED"}, {Name: "pool2", Health: "FAULTED"}},
		ZfsPoolsUnavailable: true,
	}
	if !proto.Equal(got, want) {
		t.Errorf("sampleOf =\n%v\nwant\n%v", got, want)
	}
}

// A GPU reading carries its memory figure when the GPU has one, and leaves it
// absent, never zero, for a GPU that shares the machine's memory.
func TestGPUOfKeepsAnAbsentMemoryFigure(t *testing.T) {
	cases := []struct {
		reading nodeinfo.GPUUsage
		want    *pb.GpuMeasurement
	}{
		{nodeinfo.GPUUsage{Available: true, Percent: 12, MemUsed: new(uint64(1 << 30))}, &pb.GpuMeasurement{Percent: 12, MemUsedBytes: new(uint64(1 << 30))}},
		{nodeinfo.GPUUsage{Available: true, Percent: 96}, &pb.GpuMeasurement{Percent: 96}},
	}
	for _, c := range cases {
		if got := gpuOf(c.reading).GetMeasured(); !proto.Equal(got, c.want) {
			t.Fatalf("gpuOf(%+v) = %v, want %v", c.reading, got, c.want)
		}
	}
}
