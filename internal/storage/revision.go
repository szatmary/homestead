package storage

// Revision is the storage revision of this program, which the storage-client
// reports on its socket. A storage-client that runs on through an update is
// restarted only if its revision differs from the daemon's, so it is raised
// when a change makes an old storage-client wrong beside a new daemon or new
// servers: in the protocol of its socket, the share protocol, the files in
// the data directory both read, or a storage bug too serious to leave
// running.
const Revision uint32 = 1
