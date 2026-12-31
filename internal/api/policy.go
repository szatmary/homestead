package api

import (
	"fmt"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
)

// Access is what a call needs of its caller (public.proto, "Access").
type Access int

// The zero Access is none of these, so a policy whose access is unset allows
// no call (newInterceptor).
const (
	// AccessNone allows anyone.
	AccessNone Access = iota + 1
	// AccessRead needs a session, or a token whose scope allows reads.
	AccessRead
	// AccessWrite needs a session, or a token whose scope allows writes.
	AccessWrite
	// AccessSession needs the browser session cookie: no token allows it.
	AccessSession
)

func (a Access) String() string {
	switch a {
	case AccessNone:
		return "none"
	case AccessRead:
		return "read"
	case AccessWrite:
		return "write"
	case AccessSession:
		return "session"
	}
	return fmt.Sprintf("Access(%d)", int(a))
}

// allows reports whether p, an authenticated caller, may make a call that
// needs a, which is not AccessNone: such a call needs no caller.
func (a Access) allows(p auth.Principal) bool {
	switch a {
	case AccessRead:
		return p.Allows(auth.ScopeRead)
	case AccessWrite:
		return p.Allows(auth.ScopeWrite)
	case AccessSession:
		return p.Session
	}
	return false
}

// Policy is what one call needs and does.
type Policy struct {
	// Access is what the call needs of its caller.
	Access Access
	// Mutates says the call writes to the store, or is the leader's to
	// decide or to know, so only the leader can serve it: a node that does not lead
	// forwards it (Forwarder).
	Mutates bool
	// MakesToken says the call issues an API token, or adds an SSH key, so it is
	// refused while the cluster is open, not allowed as every other call is then:
	// setting the first password revokes no token, so one made while anyone could
	// make it would outlive the open time (controller's ruling). A session, the
	// other credential, needs Login, and so a password.
	MakesToken bool
}

// Policies holds the policy of every call of the public API, by its Connect
// procedure, as public.proto states each call's access. A call with no policy
// is refused (newInterceptor).
var Policies = map[string]Policy{
	pbconnect.SetupServiceStatusProcedure:   {Access: AccessNone},
	pbconnect.SetupServiceCompleteProcedure: {Access: AccessNone, Mutates: true},

	pbconnect.AuthServiceLoginProcedure:          {Access: AccessNone, Mutates: true},
	pbconnect.AuthServiceLogoutProcedure:         {Access: AccessSession, Mutates: true},
	pbconnect.AuthServiceChangePasswordProcedure: {Access: AccessSession, Mutates: true},

	pbconnect.TokenServiceCreateProcedure: {Access: AccessWrite, Mutates: true, MakesToken: true},
	pbconnect.TokenServiceListProcedure:   {Access: AccessRead},
	pbconnect.TokenServiceRevokeProcedure: {Access: AccessWrite, Mutates: true},

	pbconnect.SettingsServiceGetProcedure: {Access: AccessRead},
	pbconnect.SettingsServiceSetProcedure: {Access: AccessWrite, Mutates: true},

	pbconnect.SSHKeyServiceAddProcedure:    {Access: AccessWrite, Mutates: true, MakesToken: true},
	pbconnect.SSHKeyServiceListProcedure:   {Access: AccessRead},
	pbconnect.SSHKeyServiceRemoveProcedure: {Access: AccessWrite, Mutates: true},

	pbconnect.ClusterServiceInfoProcedure: {Access: AccessNone},

	pbconnect.NodesServiceListProcedure:          {Access: AccessRead},
	pbconnect.NodesServiceGetProcedure:           {Access: AccessRead},
	pbconnect.NodesServiceWatchProcedure:         {Access: AccessRead},
	pbconnect.NodesServiceHistoryProcedure:       {Access: AccessRead},
	pbconnect.NodesServiceApproveProcedure:       {Access: AccessWrite, Mutates: true},
	pbconnect.NodesServiceRejectProcedure:        {Access: AccessWrite, Mutates: true},
	pbconnect.NodesServiceRemoveProcedure:        {Access: AccessWrite, Mutates: true},
	pbconnect.NodesServiceUpdateProcedure:        {Access: AccessWrite, Mutates: true},
	pbconnect.NodesServiceShareDeviceProcedure:   {Access: AccessWrite, Mutates: true},
	pbconnect.NodesServiceUnshareDeviceProcedure: {Access: AccessWrite, Mutates: true},

	pbconnect.SecretsServiceSetProcedure:       {Access: AccessWrite, Mutates: true},
	pbconnect.SecretsServiceDeleteProcedure:    {Access: AccessWrite, Mutates: true},
	pbconnect.SecretsServiceListNamesProcedure: {Access: AccessRead},

	pbconnect.NetworkFoldersServiceSaveProcedure:   {Access: AccessWrite, Mutates: true},
	pbconnect.NetworkFoldersServiceUpdateProcedure: {Access: AccessWrite, Mutates: true},
	pbconnect.NetworkFoldersServiceRemoveProcedure: {Access: AccessWrite, Mutates: true},
	pbconnect.NetworkFoldersServiceBrowseProcedure: {Access: AccessWrite},

	// The registry's copy in charge takes an image's deletion from any node
	// that holds the store: it changes the registry's folder, not the store.
	// The leader stores what a check found, and has the images that updates
	// under way download, which aren't old, in its store first.
	pbconnect.ImagesServiceListProcedure:          {Access: AccessRead},
	pbconnect.ImagesServiceCheckProcedure:         {Access: AccessRead, Mutates: true},
	pbconnect.ImagesServiceRemoveProcedure:        {Access: AccessWrite},
	pbconnect.ImagesServiceListOldProcedure:       {Access: AccessRead, Mutates: true},
	pbconnect.ImagesServiceRemoveOldProcedure:     {Access: AccessWrite, Mutates: true},
	pbconnect.ImagesServiceRemoveOldTagsProcedure: {Access: AccessWrite, Mutates: true},

	// The leader runs the builds, and knows how each stands; the calls that
	// change a recipe are its too, as it must not be building it. A
	// recipe's files are read from any node that holds the store.
	pbconnect.RecipesServiceListProcedure:      {Access: AccessRead, Mutates: true},
	pbconnect.RecipesServiceFilesProcedure:     {Access: AccessRead},
	pbconnect.RecipesServiceFileProcedure:      {Access: AccessRead},
	pbconnect.RecipesServiceCommitsProcedure:   {Access: AccessRead},
	pbconnect.RecipesServiceLogProcedure:       {Access: AccessRead, Mutates: true},
	pbconnect.RecipesServiceBuildProcedure:     {Access: AccessWrite, Mutates: true},
	pbconnect.RecipesServiceSetSourceProcedure: {Access: AccessWrite, Mutates: true},
	pbconnect.RecipesServiceCancelProcedure:    {Access: AccessWrite, Mutates: true},
	pbconnect.RecipesServiceDeleteProcedure:    {Access: AccessWrite, Mutates: true},
	pbconnect.RecipesServiceDeployProcedure:    {Access: AccessWrite, Mutates: true},

	pbconnect.WorkloadsServiceCreateProcedure:         {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceUpdateProcedure:         {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceRemoveProcedure:         {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceStopProcedure:           {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceStartProcedure:          {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceRestartProcedure:        {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceMoveProcedure:           {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceUpdateImageProcedure:    {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceGoBackProcedure:         {Access: AccessWrite, Mutates: true},
	pbconnect.WorkloadsServiceFieldsFromFileProcedure: {Access: AccessRead},
	pbconnect.WorkloadsServiceFileFromFieldsProcedure: {Access: AccessRead},
	pbconnect.WorkloadsServiceImageFoldersProcedure:   {Access: AccessWrite},
	pbconnect.WorkloadsServiceListProcedure:           {Access: AccessRead},
	pbconnect.WorkloadsServiceWatchProcedure:          {Access: AccessRead},
	pbconnect.WorkloadsServiceLogsProcedure:           {Access: AccessRead},

	// The leader runs the jobs and writes their records; List is read on any
	// store holder.
	pbconnect.JobsServiceListProcedure:   {Access: AccessRead},
	pbconnect.JobsServiceSetProcedure:    {Access: AccessWrite, Mutates: true},
	pbconnect.JobsServiceRemoveProcedure: {Access: AccessWrite, Mutates: true},
	pbconnect.JobsServicePauseProcedure:  {Access: AccessWrite, Mutates: true},
	pbconnect.JobsServiceResumeProcedure: {Access: AccessWrite, Mutates: true},
	pbconnect.JobsServiceRunProcedure:    {Access: AccessWrite, Mutates: true},
	// The leader runs the update, and only its memory holds the newest
	// release found.
	pbconnect.UpdatesServiceStatusProcedure: {Access: AccessRead, Mutates: true},
	pbconnect.UpdatesServiceCheckProcedure:  {Access: AccessWrite, Mutates: true},
	pbconnect.UpdatesServiceStartProcedure:  {Access: AccessWrite, Mutates: true},
	pbconnect.UpdatesServiceStopProcedure:   {Access: AccessWrite, Mutates: true},
}
