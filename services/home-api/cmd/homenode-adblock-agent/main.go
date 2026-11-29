package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const socketPath = "/var/run/homenode-adblock.sock"

var settingMu sync.Mutex

type setting struct {
	Enabled *bool `json:"enabled"`
}

type state struct {
	Enabled bool `json:"enabled"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if os.Geteuid() != 0 {
		return errors.New("adblock agent must run as root")
	}
	gidValue := strings.TrimSpace(os.Getenv("HOMENODE_ADBLOCK_GID"))
	if gidValue == "" {
		group, err := user.LookupGroup("transmission")
		if err != nil {
			return fmt.Errorf("lookup transmission group: %w", err)
		}
		gidValue = group.Gid
	}
	gid, err := strconv.Atoi(gidValue)
	if err != nil || gid < 0 {
		return errors.New("invalid HOMENODE_ADBLOCK_GID")
	}
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to replace non-socket at %s", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return fmt.Errorf("remove stale socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	previousUmask := syscall.Umask(0117)
	listener, err := net.Listen("unix", socketPath)
	syscall.Umask(previousUmask)
	if err != nil {
		return fmt.Errorf("listen on control socket: %w", err)
	}
	defer func() {
		listener.Close()
		os.Remove(socketPath)
	}()
	if err := os.Chown(socketPath, 0, gid); err != nil {
		return fmt.Errorf("set socket group: %w", err)
	}
	if err := os.Chmod(socketPath, 0660); err != nil {
		return fmt.Errorf("set socket permissions: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", statusHandler)
	mux.HandleFunc("POST /set", setHandler)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	return server.Serve(listener)
}

func statusHandler(w http.ResponseWriter, _ *http.Request) {
	settingMu.Lock()
	defer settingMu.Unlock()
	current, err := readState()
	if err != nil {
		http.Error(w, "cannot read adblock state", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, current)
}

func setHandler(w http.ResponseWriter, r *http.Request) {
	settingMu.Lock()
	defer settingMu.Unlock()
	var input setting
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Enabled == nil {
		http.Error(w, "enabled must be a boolean", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		http.Error(w, "request must contain one JSON object", http.StatusBadRequest)
		return
	}
	value := "0"
	if *input.Enabled {
		value = "1"
	}
	previous, err := readState()
	if err != nil {
		http.Error(w, "cannot read current adblock setting", http.StatusInternalServerError)
		return
	}
	if err := runCommand("uci", "set", "adblock-fast.config.enabled="+value); err != nil {
		http.Error(w, "cannot update adblock setting", http.StatusInternalServerError)
		return
	}
	if err := runCommand("uci", "commit", "adblock-fast"); err != nil {
		http.Error(w, "cannot save adblock setting", http.StatusInternalServerError)
		return
	}
	action := "stop"
	if *input.Enabled {
		action = "start"
	}
	if err := runCommand("/etc/init.d/adblock-fast", action); err != nil {
		oldValue := "0"
		oldAction := "stop"
		if previous.Enabled {
			oldValue = "1"
			oldAction = "start"
		}
		_ = runCommand("uci", "set", "adblock-fast.config.enabled="+oldValue)
		_ = runCommand("uci", "commit", "adblock-fast")
		_ = runCommand("/etc/init.d/adblock-fast", oldAction)
		http.Error(w, "cannot apply adblock setting", http.StatusInternalServerError)
		return
	}
	current, err := readState()
	if err != nil {
		http.Error(w, "cannot verify adblock state", http.StatusInternalServerError)
		return
	}
	if current.Enabled != *input.Enabled {
		http.Error(w, "adblock did not save the requested setting", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, current)
}

func readState() (state, error) {
	value, err := exec.Command("uci", "-q", "get", "adblock-fast.config.enabled").Output()
	if err != nil {
		return state{}, err
	}
	enabled := strings.TrimSpace(string(value)) == "1" || strings.EqualFold(strings.TrimSpace(string(value)), "true")
	return state{Enabled: enabled}, nil
}

func runCommand(name string, args ...string) error {
	command := exec.Command(name, args...)
	output, err := command.CombinedOutput()
	if err != nil {
		log.Printf("command %s failed: %v (%s)", name, err, strings.TrimSpace(string(output)))
	}
	return err
}

func writeJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)
}
