// Package gopher is used to start and change the core settings for the Gopher Game Server. The
// type ServerSettings contains all the parameters for changing the core settings. You can either
// pass a ServerSettings when calling Server.Start() or nil if you want to use the default server
// settings.
package gopher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hewiefreeman/GopherGameServer/actions"
	"github.com/hewiefreeman/GopherGameServer/core"
	"github.com/hewiefreeman/GopherGameServer/database"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

/////////// TO DOs:
///////////    - Make authentication for GopherDB
///////////	- Admin tools
///////////    - More useful command-line macros

// ServerSettings are the core settings for the Gopher Game Server. You must fill one of these out to customize
// the server's functionality to your liking.
type ServerSettings struct {
	ServerName     string // The server's name. Used for the server's ownership of private Rooms. (Required)
	MaxConnections int    // The maximum amount of concurrent connections the server will accept. Setting this to 0 means infinite.

	HostName  string // Server's host name. Use 'https://' for TLS connections. (ex: 'https://example.com') (Required)
	HostAlias string // Server's host alias name. Use 'https://' for TLS connections. (ex: 'https://www.example.com')
	IP        string // Server's IP address. (Required)
	Port      int    // Server's port. (Required)

	TLS         bool   // Enables TLS/SSL connections.
	CertFile    string // SSL/TLS certificate file location (starting from system's root folder). (Required for TLS)
	PrivKeyFile string // SSL/TLS private key file location (starting from system's root folder). (Required for TLS)

	OriginOnly bool // When enabled, the server declines connections made from outside the origin server (Admin logins always check origin). IMPORTANT: Enable this for web apps and LAN servers.

	MultiConnect   bool  // Enables multiple connections under the same User. When enabled, will override KickDupOnLogin's functionality.
	MaxUserConns   uint8 // Overrides the default (255) of maximum simultaneous connections on a single User
	KickDupOnLogin bool  // When enabled, a logged in User will be disconnected from service when another User logs in with the same name.

	UserRoomControl   bool // Enables Users to create Rooms, invite/uninvite(AKA revoke) other Users to their owned private rooms, and destroy their owned rooms.
	RoomDeleteOnLeave bool // When enabled, Rooms created by a User will be deleted when the owner leaves. WARNING: If disabled, you must remember to at some point delete the rooms created by Users, or they will pile up endlessly!

	EnableSqlFeatures bool   // Enables the built-in SQL User authentication and friending. NOTE: It is HIGHLY recommended to use TLS over an SSL/HTTPS connection when using the SQL features. Otherwise, sensitive User information can be compromised with network "snooping" (AKA "sniffing").
	SqlIP             string // SQL Database IP address. (Required for SQL features)
	SqlPort           int    // SQL Database port. (Required for SQL features)
	SqlProtocol       string // The protocol to use while comminicating with the MySQL database. Most use either 'udp' or 'tcp'. (Required for SQL features)
	SqlUser           string // SQL user name (Required for SQL features)
	SqlPassword       string // SQL user password (Required for SQL features)
	SqlDatabase       string // SQL database name (Required for SQL features)
	EncryptionCost    int    // The amount of encryption iterations the server will run when storing and checking passwords. The higher the number, the longer encryptions take, but are more secure. Default is 4, range is 4-31.
	CustomLoginColumn string // The custom AccountInfoColumn you wish to use for logging in instead of the default name column.
	RememberMe        bool   // Enables the "Remember Me" login feature. You can read more about this in project's wiki.

	EnableRecovery   bool   // Enables the recovery of all Rooms, their settings, and their variables on start-up after terminating the server.
	RecoveryLocation string // The folder location (starting from system's root folder) where you would like to store the recovery data. (Required for recovery)

	AdminLogin    string // The login name for the Admin Tools (Required for Admin Tools)
	AdminPassword string // The password for the Admin Tools (Required for Admin Tools)
}

type serverRestore struct {
	R map[string]core.RoomRecoveryState
}

// RecoveryResult is the outcome of attempting to recover rooms from the recovery folder on start-up.
type RecoveryResult struct {
	// Recovered is the number of rooms successfully restored.
	Recovered int
	// Candidate is the file name of the newest valid snapshot that was used, or empty when no
	// usable snapshot was found.
	Candidate string
	// Reason explains why no rooms were recovered when Recovered is 0. It is empty when rooms
	// were recovered, or set to one of RecoveryReason*.
	Reason string
	// Errors holds every non-fatal problem encountered while looking for or parsing snapshots
	// and restoring individual rooms.
	Errors []error
}

// Explicit recovery outcomes reported in RecoveryResult.Reason.
const (
	RecoveryReasonOK            = ""
	RecoveryReasonReadDirFailed = "could not read recovery directory"
	RecoveryReasonNoCandidates  = "no recovery snapshots found"
	RecoveryReasonAllInvalid    = "no valid recovery snapshot could be parsed"
	RecoveryReasonEmptySnapshot = "recovery snapshot contained no rooms"
)

var (
	httpServer   *http.Server
	httpServerMu sync.Mutex

	settings *ServerSettings

	// stateMu guards serverStarted, serverPaused and serverStopping. These flags are read from
	// HTTP handler goroutines (socketInitializer) while Start/Pause/Resume/ShutDown mutate them,
	// so every access must go through the state* helpers below.
	stateMu        sync.Mutex
	serverStarted  bool       = false
	serverPaused   bool       = false
	serverStopping bool       = false
	serverEndChan  chan error = make(chan error, 1)
	// serverDoneChan is closed when a Start() invocation fully returns. ShutDown() waits on it so
	// callers (and tests) know the previous server goroutine has exited before starting another.
	serverDoneChan chan struct{} = make(chan struct{})

	startCallback         func()
	pauseCallback         func()
	stopCallback          func()
	resumeCallback        func()
	clientConnectCallback func(*http.ResponseWriter, *http.Request) bool

	//SERVER VERSION NUMBER
	version string = "1.0-BETA.2"
)

// stateIsRunning reports whether the server has started and is not paused/stopping.
func stateIsRunning() bool {
	stateMu.Lock()
	running := serverStarted && !serverPaused && !serverStopping
	stateMu.Unlock()
	return running
}

// stateIsFrozen reports whether new connections/logins must be rejected (paused or stopping).
func stateIsFrozen() bool {
	stateMu.Lock()
	frozen := serverPaused || serverStopping
	stateMu.Unlock()
	return frozen
}

func stateSet(started, paused, stopping bool) {
	stateMu.Lock()
	serverStarted = started
	serverPaused = paused
	serverStopping = stopping
	stateMu.Unlock()
}

func stateSetStarted(val bool) {
	stateMu.Lock()
	serverStarted = val
	stateMu.Unlock()
}

func stateSetPaused(val bool) {
	stateMu.Lock()
	serverPaused = val
	stateMu.Unlock()
}

func stateSetStopping(val bool) {
	stateMu.Lock()
	serverStopping = val
	stateMu.Unlock()
}

func stateIsStopping() bool {
	stateMu.Lock()
	stopping := serverStopping
	stateMu.Unlock()
	return stopping
}

// setHTTPServer stores the active HTTP server under its own lock.
func setHTTPServer(s *http.Server) {
	httpServerMu.Lock()
	httpServer = s
	httpServerMu.Unlock()
}

func getHTTPServer() *http.Server {
	httpServerMu.Lock()
	s := httpServer
	httpServerMu.Unlock()
	return s
}

//////////////////////////////////////////////////////////////////////////////////////////////////////
//   Server start-up   ///////////////////////////////////////////////////////////////////////////////
//////////////////////////////////////////////////////////////////////////////////////////////////////

// Start will start the server. Call with a pointer to your `ServerSettings` (or nil for defaults) to start the server. The default
// settings are for local testing ONLY. There are security-related options in `ServerSettings`
// for SSL/TLS, connection origin testing, administrator tools, and more. It's highly recommended to look into
// all `ServerSettings` options to tune the server for your desired functionality and security needs.
//
// This function will block the thread that it is ran on until the server either errors, or is manually shut-down. To run code after the
// server starts/stops/pauses/etc, use the provided server callback setter functions.
func Start(s *ServerSettings) {
	stateMu.Lock()
	if serverStarted || serverPaused {
		stateMu.Unlock()
		return
	}
	stateMu.Unlock()
	resetServerLifecycle()
	// Signal full termination of this invocation on every exit path.
	defer close(serverDoneChan)
	stateSetStarted(true)
	fmt.Println("  _______                __\n |   _   |.-----..-----.|  |--..-----..----.\n |.  |___||. _  ||. _  ||.    ||. -__||.  _|\n |.  |   ||:. . ||:. __||: |: ||:    ||: |\n |:  |   |'-----'|: |   '--'--''-----''--'\n |::.. . |       '--' - Game Server -\n '-------'\n\n ")
	fmt.Println("Starting server...")
	// Set server settings
	if s != nil {
		if !s.verify() {
			// Verify failed before the server came up: clear lifecycle flags so Start can be retried.
			stateSet(false, false, false)
			return
		}
		settings = s
	} else {
		// Default localhost settings
		fmt.Println("Using default settings...")
		settings = &ServerSettings{
			ServerName:     "!server!",
			MaxConnections: 0,

			HostName:  "localhost",
			HostAlias: "localhost",
			IP:        "localhost",
			Port:      8080,

			TLS:         false,
			CertFile:    "",
			PrivKeyFile: "",

			OriginOnly: false,

			MultiConnect:   false,
			KickDupOnLogin: false,

			UserRoomControl:   true,
			RoomDeleteOnLeave: true,

			EnableSqlFeatures: false,
			SqlIP:             "localhost",
			SqlPort:           3306,
			SqlProtocol:       "tcp",
			SqlUser:           "user",
			SqlPassword:       "password",
			SqlDatabase:       "database",
			EncryptionCost:    4,
			CustomLoginColumn: "",
			RememberMe:        false,

			EnableRecovery:   false,
			RecoveryLocation: "C:/",

			AdminLogin:    "admin",
			AdminPassword: "password"}
	}

	// Update package settings
	core.SettingsSet((*settings).KickDupOnLogin, (*settings).ServerName, (*settings).RoomDeleteOnLeave, (*settings).EnableSqlFeatures,
		(*settings).RememberMe, (*settings).MultiConnect, (*settings).MaxUserConns)

	// Notify packages of server start
	core.SetServerStarted(true)
	actions.SetServerStarted(true)
	database.SetServerStarted(true)

	// Start database
	if (*settings).EnableSqlFeatures {
		fmt.Println("Initializing database...")
		dbErr := database.Init((*settings).SqlUser, (*settings).SqlPassword, (*settings).SqlDatabase,
			(*settings).SqlProtocol, (*settings).SqlIP, (*settings).SqlPort, (*settings).EncryptionCost,
			(*settings).RememberMe, (*settings).CustomLoginColumn)
		if dbErr != nil {
			fmt.Println("Database error:", dbErr.Error())
			fmt.Println("Shutting down...")
			stateSet(false, false, false)
			return
		}
		fmt.Println("Database initialized")
	}

	// Recover state
	if settings.EnableRecovery {
		result := recoverState()
		logRecoveryResult(result)
	}

	// Start socket listener
	if settings.TLS {
		setHTTPServer(makeServer("/wss", settings.TLS))
	} else {
		setHTTPServer(makeServer("/ws", settings.TLS))
	}

	// Run callback
	if startCallback != nil {
		startCallback()
	}

	// Start macro listener
	go macroListener()

	fmt.Println("Startup complete")

	// Wait for server shutdown
	doneErr := <-serverEndChan

	if doneErr != http.ErrServerClosed {
		fmt.Println("Fatal server error:", doneErr.Error())

		if !stateIsStopping() {
			if shutErr := shutDownAfterFatal(); shutErr != nil {
				fmt.Println("Error during shut-down:", shutErr.Error())
			}
		}
	}

	fmt.Println("Server shut-down completed")

	if stopCallback != nil {
		stopCallback()
	}
}

func (settings *ServerSettings) verify() bool {
	if settings.ServerName == "" {
		fmt.Println("ServerName in ServerSettings is required. Shutting down...")
		return false

	} else if settings.HostName == "" || settings.IP == "" || settings.Port < 1 {
		fmt.Println("HostName, IP, and Port in ServerSettings are required. Shutting down...")
		return false

	} else if settings.TLS == true && (settings.CertFile == "" || settings.PrivKeyFile == "") {
		fmt.Println("CertFile and PrivKeyFile in ServerSettings are required for a TLS connection. Shutting down...")
		return false

	} else if settings.EnableSqlFeatures == true && (settings.SqlIP == "" || settings.SqlPort < 1 || settings.SqlProtocol == "" ||
		settings.SqlUser == "" || settings.SqlPassword == "" || settings.SqlDatabase == "") {
		fmt.Println("SqlIP, SqlPort, SqlProtocol, SqlUser, SqlPassword, and SqlDatabase in ServerSettings are required for the SQL features. Shutting down...")
		return false

	} else if settings.EnableRecovery == true && settings.RecoveryLocation == "" {
		fmt.Println("RecoveryLocation in ServerSettings is required for server recovery. Shutting down...")
		return false

	} else if settings.EnableRecovery {
		// Check if invalid file location
		if _, err := os.Stat(settings.RecoveryLocation); err != nil {
			fmt.Println("RecoveryLocation error:", err)
			fmt.Println("Shutting down...")
			return false
		}
		var d []byte
		if err := os.WriteFile(settings.RecoveryLocation+"/test.txt", d, 0644); err != nil {
			fmt.Println("RecoveryLocation error:", err)
			fmt.Println("Shutting down...")
			return false
		}
		os.Remove(settings.RecoveryLocation + "/test.txt")

	} else if settings.AdminLogin == "" || settings.AdminPassword == "" {
		fmt.Println("AdminLogin and AdminPassword in ServerSettings are required. Shutting down...")
		return false
	}

	return true
}

func makeServer(handleDir string, tls bool) *http.Server {
	// Use a dedicated ServeMux per server so Start() can be called more than once in the same
	// process without panicking on a duplicate DefaultServeMux registration.
	mux := http.NewServeMux()
	mux.HandleFunc(handleDir, socketInitializer)
	server := &http.Server{Addr: settings.IP + ":" + strconv.Itoa(settings.Port), Handler: mux}
	if tls {
		go func() {
			err := server.ListenAndServeTLS(settings.CertFile, settings.PrivKeyFile)
			serverEndChan <- err
		}()
	} else {
		go func() {
			err := server.ListenAndServe()
			serverEndChan <- err
		}()
	}

	//
	return server
}

//////////////////////////////////////////////////////////////////////////////////////////////////////
//   Server actions   ////////////////////////////////////////////////////////////////////////////////
//////////////////////////////////////////////////////////////////////////////////////////////////////

// Pause will log all Users off and prevent anyone from logging in or establishing new connections.
// All rooms and their variables created by the server will remain in memory. Same goes for rooms
// created by Users unless RoomDeleteOnLeave in ServerSettings is set to true.
func Pause() {
	stateMu.Lock()
	alreadyPaused := serverPaused
	serverPaused = true
	stateMu.Unlock()
	if !alreadyPaused {
		fmt.Println("Pausing server...")

		// Freeze first so no new logins/connections can mutate state while Users are kicked.
		core.Freeze()
		actions.Pause()
		database.Pause()

		// Kick all logged-in Users. Rooms and their variables stay in memory.
		core.Pause()

		// Close every remaining socket (including connections that never logged in) so their
		// session loops exit and return their connection slots.
		conns.closeAll()

		// Run callback
		if pauseCallback != nil {
			pauseCallback()
		}

		fmt.Println("Server paused")

		stateSetStarted(false)
	}

}

// Resume will allow Users to login again after pausing the server.
func Resume() {
	stateMu.Lock()
	paused := serverPaused
	stateMu.Unlock()
	if paused {
		stateSetStarted(true)

		fmt.Println("Resuming server...")
		core.Resume()
		actions.Resume()
		database.Resume()

		// Run callback
		if resumeCallback != nil {
			resumeCallback()
		}

		fmt.Println("Server resumed")

		stateSetPaused(false)
	}
}

// ShutDown will log all Users off, save the state of the server if EnableRecovery in ServerSettings is set to true, then shut the server down.
// The snapshot is taken BEFORE any User is disconnected so rooms, invite lists and variables are captured intact: the server is
// first frozen (new connections and logins are rejected), the room snapshot is written, and only then are online Users kicked.
func ShutDown() error {
	if !stateIsStopping() {
		stateSetStopping(true)
		fmt.Println("Disconnecting users...")

		// 1. Freeze: reject new connections and logins before touching any room or User.
		core.Freeze()
		actions.Pause()
		database.Pause()

		// 2. Take the room snapshot while every room is still intact. A write failure is
		//    observable and no half-written file is ever left behind (see writeState).
		if settings.EnableRecovery {
			if saveErr := saveState(); saveErr != nil {
				// Surface the failed snapshot, but still kick Users and stop the HTTP server so
				// no connection or listener is leaked before returning the error.
				fmt.Println("Error saving state:", saveErr)
				core.Pause()
				conns.closeAll()
				getHTTPServer().Shutdown(context.Background())
				stateSet(false, false, true)
				waitForStartExit(10 * time.Second)
				return saveErr
			}
		}

		// 3. Kick all Users now that the snapshot is safely on disk.
		core.Pause()

		// Close every remaining socket so all connection slots are returned before the listener
		// stops accepting.
		conns.closeAll()

		// 4. Shut server down. This causes ListenAndServe to return and the blocked Start() to
		//    proceed toward its own exit.
		fmt.Println("Shutting server down...")
		shutdownErr := getHTTPServer().Shutdown(context.Background())
		if shutdownErr != http.ErrServerClosed && shutdownErr != nil {
			return shutdownErr
		}

		// 5. Clear the lifecycle flags so Start() can run again in the same process. The rooms
		//    survive in memory and are reconciled by recovery on the next Start (in tests this is
		//    what proves the snapshot on disk, not leftover memory, rebuilt the rooms).
		stateSet(false, false, true)

		// 6. Wait for the Start() goroutine to fully return so a later Start() cannot race with
		//    this run's teardown.
		if !waitForStartExit(10 * time.Second) {
			return errors.New("timed out waiting for the previous server to fully stop")
		}
	}
	//
	return nil
}

// shutDownAfterFatal mirrors ShutDown's safe ordering when the HTTP server died on its own.
func shutDownAfterFatal() error {
	stateSetStopping(true)

	// 1. Freeze new connections and logins.
	core.Freeze()
	actions.Pause()
	database.Pause()

	// 2. Snapshot rooms while they are still intact.
	var saveErr error
	if settings.EnableRecovery {
		saveErr = saveState()
		if saveErr != nil {
			fmt.Println("Error saving state:", saveErr)
		}
	}

	// 3. Kick all Users.
	core.Pause()

	// Close every remaining socket so all connection slots are returned.
	conns.closeAll()

	stateSetStarted(false)
	stateSetPaused(false)

	//
	return saveErr
}

// resetServerLifecycle clears the package-level lifecycle flags and connection counter so Start()
// can be invoked again in the same process (e.g. in tests). Rooms are intentionally NOT cleared:
// recovery is responsible for repopulating them. Callbacks are deliberately preserved because the
// public API only allows registering them before Start, so a re-Start must keep them in effect.
func resetServerLifecycle() {
	stateMu.Lock()
	serverStarted = false
	serverPaused = false
	serverStopping = false
	stateMu.Unlock()
	serverEndChan = make(chan error, 1)
	serverDoneChan = make(chan struct{})
	setHTTPServer(nil)
	conns.reset()
	actions.ResetState()
	database.ResetState()
	core.ResetState()
}

// waitForStartExit blocks until the current Start() goroutine has fully returned. It is called by
// ShutDown() so that a subsequent Start() in the same process cannot race with the previous run.
func waitForStartExit(timeout time.Duration) bool {
	ch := serverDoneChan
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

//////////////////////////////////////////////////////////////////////////////////////////////////////
//   Saving and recovery   ///////////////////////////////////////////////////////////////////////////
//////////////////////////////////////////////////////////////////////////////////////////////////////

// recoveryFilePrefix and recoveryFileSuffix identify Gopher recovery snapshot files.
const (
	recoveryFilePrefix = "Gopher Recovery"
	recoveryFileSuffix = ".grf"
)

func saveState() error {
	fmt.Println("Saving server state...")
	saveErr := writeState(getState(), settings.RecoveryLocation)
	if saveErr != nil {
		fmt.Println("Error saving state:", saveErr)
		return saveErr
	}
	fmt.Println("Save state successful")
	return nil
}

// writeState marshals the room snapshot and writes it atomically: data is first written to a
// temporary file in the same folder, synced, and only renamed to the final file name once the
// whole write succeeded. A failure therefore can never leave a half-written snapshot that a
// later start-up might mistake for a valid one. Any temporary file left behind is removed.
func writeState(stateObj serverRestore, saveFolder string) error {
	state, err := json.MarshalIndent(stateObj, "", "    ")
	if err != nil {
		return fmt.Errorf("failed to marshal recovery state: %w", err)
	}

	finalPath := filepath.Join(saveFolder, recoveryFilePrefix+" - "+time.Now().Format("2006-01-02 15-04-05")+recoveryFileSuffix)
	tmpPath := finalPath + ".tmp"

	// Clean up a stale temp file no matter how this function exits.
	defer func() {
		if _, statErr := os.Stat(tmpPath); statErr == nil {
			os.Remove(tmpPath)
		}
	}()

	tmpFile, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("failed to create recovery file: %w", err)
	}

	if _, err = tmpFile.Write(state); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write recovery file: %w", err)
	}
	// Flush to disk before the rename so the final file is complete on durable storage.
	if err = tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to sync recovery file: %w", err)
	}
	if err = tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close recovery file: %w", err)
	}

	// Atomic replace: readers either see the old file or the complete new one, never a partial.
	if err = os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("failed to finalize recovery file: %w", err)
	}

	return nil
}

func getState() serverRestore {
	return serverRestore{
		R: core.GetRoomsState(),
	}
}

// recoverState finds the newest VALID snapshot in the recovery folder and restores its rooms.
// Instead of silently giving up, it returns an explicit RecoveryResult describing every outcome:
// an unreadable folder, no candidate files, snapshots that all fail to parse, an empty snapshot,
// or the number of rooms restored (along with any per-room errors).
func recoverState() RecoveryResult {
	fmt.Println("Recovering previous state...")
	result := RecoveryResult{Errors: []error{}}

	entries, readErr := os.ReadDir(settings.RecoveryLocation)
	if readErr != nil {
		result.Reason = RecoveryReasonReadDirFailed
		result.Errors = append(result.Errors, readErr)
		return result
	}

	// Collect snapshot candidates, newest modification time first.
	type candidate struct {
		name string
		mod  time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, recoveryFilePrefix) || !strings.HasSuffix(name, recoveryFileSuffix) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			result.Errors = append(result.Errors, fmt.Errorf("could not stat recovery file '%s': %w", name, infoErr))
			continue
		}
		candidates = append(candidates, candidate{name: name, mod: info.ModTime()})
	}

	if len(candidates) == 0 {
		result.Reason = RecoveryReasonNoCandidates
		return result
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mod.Equal(candidates[j].mod) {
			return candidates[i].name > candidates[j].name
		}
		return candidates[i].mod.After(candidates[j].mod)
	})

	// Walk newest -> oldest and use the first snapshot that parses into usable content.
	var recovery serverRestore
	var used string
	for _, cand := range candidates {
		data, readFileErr := os.ReadFile(filepath.Join(settings.RecoveryLocation, cand.name))
		if readFileErr != nil {
			result.Errors = append(result.Errors, fmt.Errorf("could not read recovery file '%s': %w", cand.name, readFileErr))
			continue
		}
		var parsed serverRestore
		if jsonErr := json.Unmarshal(data, &parsed); jsonErr != nil {
			result.Errors = append(result.Errors, fmt.Errorf("recovery file '%s' is corrupted and was skipped: %w", cand.name, jsonErr))
			continue
		}
		recovery = parsed
		used = cand.name
		break
	}

	if used == "" {
		result.Reason = RecoveryReasonAllInvalid
		return result
	}
	result.Candidate = used

	if recovery.R == nil || len(recovery.R) == 0 {
		result.Reason = RecoveryReasonEmptySnapshot
		return result
	}

	// Recover rooms: type, privacy, owner, capacity, invites and variables.
	for name, val := range recovery.R {
		room, roomErr := core.NewRoom(name, val.T, val.P, val.M, val.O)
		if roomErr != nil {
			result.Errors = append(result.Errors, fmt.Errorf("error recovering room '%s': %w", name, roomErr))
			continue
		}
		for _, userName := range val.I {
			if invErr := room.AddInvite(userName); invErr != nil {
				result.Errors = append(result.Errors, fmt.Errorf("error inviting '%s' to room '%s': %w", userName, name, invErr))
			}
		}
		if len(val.V) > 0 {
			room.SetVariables(val.V)
		}
		result.Recovered++
	}

	//
	return result
}

// logRecoveryResult prints an explicit message for every recovery outcome so start-up is never
// silent about why rooms were or were not restored.
func logRecoveryResult(result RecoveryResult) {
	for _, e := range result.Errors {
		fmt.Println("Recovery note:", e.Error())
	}
	switch result.Reason {
	case RecoveryReasonOK:
		fmt.Printf("State recovery successful: %d room(s) restored from '%s'\n", result.Recovered, result.Candidate)
	case RecoveryReasonReadDirFailed:
		fmt.Println("State recovery skipped: recovery directory could not be read")
	case RecoveryReasonNoCandidates:
		fmt.Println("State recovery skipped: no recovery snapshots were found")
	case RecoveryReasonAllInvalid:
		fmt.Println("State recovery skipped: every recovery snapshot failed to parse; no rooms were restored")
	case RecoveryReasonEmptySnapshot:
		fmt.Printf("State recovery finished: newest valid snapshot '%s' contained no rooms\n", result.Candidate)
	}
}
