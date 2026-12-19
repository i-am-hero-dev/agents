package client

import (
	"crypto/rand"
	"fmt"
	"regexp"
)

// NewSessionID returns a random (version 4) UUID for Config.SessionID.
func NewSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])  // crypto/rand.Read never fails on supported platforms
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// checkSession rejects session settings the CLI would refuse or silently
// misread, before a process is started.
func (c Config) checkSession() error {
	if c.SessionID != "" && !uuidRe.MatchString(c.SessionID) {
		return fmt.Errorf("client: SessionID %q is not a UUID", c.SessionID)
	}
	if c.ForkSession && c.Resume == "" {
		return fmt.Errorf("client: ForkSession needs Resume")
	}
	if c.SessionID != "" && c.Resume != "" && !c.ForkSession {
		return fmt.Errorf("client: set SessionID or Resume, not both (unless ForkSession)")
	}
	return nil
}
