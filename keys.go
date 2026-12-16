package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

// loadOrCreateHostKey reads this machine's identity, making one on first run.
// Clients remember its fingerprint and refuse to connect if it changes.
func loadOrCreateHostKey(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(private, "herdr-gate host key")
		if err != nil {
			return nil, err
		}
		data = pem.EncodeToMemory(block)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

// deviceList is the approved devices: one public key per line, in the usual
// authorized_keys format. It is read again on every check, so a device taken
// off the list, by `-revoke` or by hand, is refused from then on.
//
// A line that begins with the option `paused` is a device that stays approved
// but may not connect for now: `-pause` writes the word there, `-resume`
// takes it away, and so does anyone editing the file.
type deviceList struct {
	path string
	mu   sync.Mutex
}

// The word that marks a paused device, in the place the format gives a key's
// options: before the key.
const pausedOption = "paused"

// device is one line of the list.
type device struct {
	key     ssh.PublicKey
	note    string   // when and from where it was approved
	options []string // what the line says before the key
	paused  bool     // approved, but not let in until it is resumed
}

// line is the device as the list writes it.
func (e *device) line() string {
	text := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(e.key)))
	if len(e.options) > 0 {
		text = strings.Join(e.options, ",") + " " + text
	}
	if e.note != "" {
		text += " " + e.note
	}
	return text
}

// is reports whether want, a fingerprint or a key in base64, names the device.
func (e *device) is(want string) bool {
	return ssh.FingerprintSHA256(e.key) == want || keyText(e.key) == want
}

// lines returns the file's lines, each with the device it names, if any:
// comments, blank lines and lines that are not a key have none.
func (d *deviceList) lines() (lines []string, devices []*device) {
	f, err := os.Open(d.path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scan.Scan() {
		line := scan.Text()
		var entry *device
		if text := strings.TrimSpace(line); text != "" && !strings.HasPrefix(text, "#") {
			if key, note, options, _, err := ssh.ParseAuthorizedKey([]byte(text)); err == nil {
				entry = &device{key: key, note: note, options: options, paused: slices.Contains(options, pausedOption)}
			}
		}
		lines, devices = append(lines, line), append(devices, entry)
	}
	return lines, devices
}

func (d *deviceList) devices() []*device {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*device
	_, all := d.lines()
	for _, entry := range all {
		if entry != nil {
			out = append(out, entry)
		}
	}
	return out
}

// look reports whether a key is on the list, and whether it is paused there.
// Where a key has several lines and one of them is paused, it is paused.
func (d *deviceList) look(key ssh.PublicKey) (listed, paused bool) {
	want := key.Marshal()
	for _, entry := range d.devices() {
		if bytes.Equal(entry.key.Marshal(), want) {
			listed = true
			paused = paused || entry.paused
		}
	}
	return listed, paused
}

// has reports whether a device may connect: it is on the list and not paused.
func (d *deviceList) has(key ssh.PublicKey) bool {
	listed, paused := d.look(key)
	return listed && !paused
}

func (d *deviceList) count() int { return len(d.devices()) }

// add appends a device with a note saying when and from where it was approved.
func (d *deviceList) add(key ssh.PublicKey, note string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, err := os.OpenFile(d.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	note = strings.Join(strings.Fields(note), " ")
	if _, err := fmt.Fprintf(f, "%s %s\n", line, note); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// keyText is a key as the list and `-info` write it: base64 of its wire form.
func keyText(key ssh.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key.Marshal())
}

// named is what the command line gave to name a device, as is takes it: its
// fingerprint (SHA256:...) or its key in base64, with or without the key type
// in front.
func named(want string) (string, error) {
	fields := strings.Fields(want)
	if len(fields) == 0 {
		return "", errors.New("no device named")
	}
	return fields[len(fields)-1], nil // "ssh-ed25519 AAAA..." names the same key as "AAAA..."
}

// replace writes the list anew. Replaced whole: a gate reading the list sees
// the old one or the new one.
func (d *deviceList) replace(lines []string) error {
	text := strings.Join(lines, "\n")
	if len(lines) > 0 {
		text += "\n"
	}
	tmp := filepath.Join(filepath.Dir(d.path), ".authorized_keys.new")
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, d.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// remove takes the device named by want (see named) off the list, paused or
// not, and reports how many lines went. Every other line stays as it was.
func (d *deviceList) remove(want string) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	want, err := named(want)
	if err != nil {
		return 0, err
	}
	lines, devices := d.lines()
	var kept []string
	removed := 0
	for i, line := range lines {
		if entry := devices[i]; entry != nil && entry.is(want) {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if removed == 0 {
		return 0, nil
	}
	return removed, d.replace(kept)
}

// setPaused pauses the device named by want (see named), or resumes it. It
// reports how many lines name the device and how many of them it changed:
// none where the device was that way already. The line keeps its place, its
// note and any other options; every other line stays as it was.
func (d *deviceList) setPaused(want string, paused bool) (found, changed int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	want, err = named(want)
	if err != nil {
		return 0, 0, err
	}
	lines, devices := d.lines()
	for i, entry := range devices {
		if entry == nil || !entry.is(want) {
			continue
		}
		found++
		if entry.paused == paused {
			continue
		}
		entry.options = slices.DeleteFunc(entry.options, func(option string) bool { return option == pausedOption })
		if paused {
			entry.options = append([]string{pausedOption}, entry.options...)
		}
		lines[i] = entry.line()
		changed++
	}
	if changed == 0 {
		return found, 0, nil
	}
	return found, changed, d.replace(lines)
}
