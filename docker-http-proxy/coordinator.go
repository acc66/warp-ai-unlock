package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type ClaimRecord struct {
	Slot       int    `json:"slot"`
	InstanceID string `json:"instance_id"`
	BootID     string `json:"boot_id"`
	IPv4       string `json:"ipv4"`
	Colo       string `json:"colo"`
	Loc        string `json:"loc"`
	Endpoint   string `json:"endpoint"`
	BindIP     string `json:"bind_ip,omitempty"`
	UpdatedAt  int64  `json:"updated_at"`
	ExpiresAt  int64  `json:"expires_at"`
}

type claimsFile struct {
	Slots map[string]ClaimRecord `json:"slots"`
}

type ClaimCoordinator struct {
	lockPath  string
	statePath string
	bootID    string
	nowFunc   func() time.Time
}

func NewClaimCoordinator(stateDir string) (*ClaimCoordinator, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	return &ClaimCoordinator{
		lockPath:  filepath.Join(stateDir, "claims.lock"),
		statePath: filepath.Join(stateDir, "claims.json"),
		bootID:    readHostBootID(),
		nowFunc:   time.Now,
	}, nil
}

func readHostBootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (c *ClaimCoordinator) withLock(fn func(state *claimsFile, now int64) (modified bool, err error)) error {
	f, err := os.OpenFile(c.lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("flock: %w", err)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	now := c.nowFunc().Unix()
	state, pruned, err := c.readStateLocked(now)
	if err != nil {
		return err
	}

	modified, err := fn(state, now)
	if err != nil {
		return err
	}

	if modified || pruned {
		data, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal claims: %w", err)
		}
		if err := atomicWriteFile(c.statePath, data, 0o644); err != nil {
			return fmt.Errorf("write claims: %w", err)
		}
	}
	return nil
}

func (c *ClaimCoordinator) readStateLocked(now int64) (*claimsFile, bool, error) {
	state := &claimsFile{Slots: make(map[string]ClaimRecord)}
	data, err := os.ReadFile(c.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, false, nil
		}
		return nil, false, fmt.Errorf("read claims: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return state, false, nil
	}
	if err := json.Unmarshal(data, state); err != nil {
		// Recover cleanly from corrupt state rather than deadlocking all instances.
		return &claimsFile{Slots: make(map[string]ClaimRecord)}, true, nil
	}
	if state.Slots == nil {
		state.Slots = make(map[string]ClaimRecord)
	}

	pruned := false
	for k, rec := range state.Slots {
		if rec.ExpiresAt <= now || (c.bootID != "" && rec.BootID != "" && rec.BootID != c.bootID) {
			delete(state.Slots, k)
			pruned = true
		}
	}
	return state, pruned, nil
}

func (c *ClaimCoordinator) ClearSlot(slot int) error {
	key := strconv.Itoa(slot)
	return c.withLock(func(state *claimsFile, _ int64) (bool, error) {
		if _, exists := state.Slots[key]; exists {
			delete(state.Slots, key)
			return true, nil
		}
		return false, nil
	})
}

func (c *ClaimCoordinator) UsedIPs(excludeSlot int) (map[string]int, error) {
	used := make(map[string]int)
	err := c.withLock(func(state *claimsFile, _ int64) (bool, error) {
		for _, rec := range state.Slots {
			if rec.Slot == excludeSlot || rec.IPv4 == "" {
				continue
			}
			used[rec.IPv4] = rec.Slot
		}
		return false, nil
	})
	return used, err
}

func (c *ClaimCoordinator) Snapshot() (map[int]ClaimRecord, error) {
	out := make(map[int]ClaimRecord)
	err := c.withLock(func(state *claimsFile, _ int64) (bool, error) {
		for _, rec := range state.Slots {
			out[rec.Slot] = rec
		}
		return false, nil
	})
	return out, err
}

// TryClaim atomically claims ipv4 for slot iff no other active slot holds it
// and shouldClaim (if non-nil) still returns true inside the exclusive lock.
func (c *ClaimCoordinator) TryClaim(
	slot int,
	instanceID, ipv4, colo, loc, endpoint, bindIP string,
	ttl time.Duration,
	shouldClaim func() bool,
) (claimed bool, conflictSlot int, err error) {
	key := strconv.Itoa(slot)
	err = c.withLock(func(state *claimsFile, now int64) (bool, error) {
		if shouldClaim != nil && !shouldClaim() {
			return false, nil
		}
		for _, rec := range state.Slots {
			if rec.Slot != slot && rec.IPv4 == ipv4 {
				conflictSlot = rec.Slot
				return false, nil
			}
		}
		state.Slots[key] = ClaimRecord{
			Slot:       slot,
			InstanceID: instanceID,
			BootID:     c.bootID,
			IPv4:       ipv4,
			Colo:       colo,
			Loc:        loc,
			Endpoint:   endpoint,
			BindIP:     bindIP,
			UpdatedAt:  now,
			ExpiresAt:  now + int64(ttl.Seconds()),
		}
		claimed = true
		return true, nil
	})
	return claimed, conflictSlot, err
}

// Refresh renews slot's lease and enforces deterministic collision tie-breaking:
// if a lower-numbered slot holds the same IPv4, the higher-numbered slot yields.
func (c *ClaimCoordinator) Refresh(
	slot int,
	instanceID, ipv4, colo, loc, endpoint, bindIP string,
	ttl time.Duration,
) (ok bool, conflictSlot int, err error) {
	key := strconv.Itoa(slot)
	err = c.withLock(func(state *claimsFile, now int64) (bool, error) {
		for _, rec := range state.Slots {
			if rec.Slot == slot || rec.IPv4 != ipv4 {
				continue
			}
			// Deterministic tie-breaker: lower slot keeps the IP, higher slot yields.
			if rec.Slot < slot {
				conflictSlot = rec.Slot
				if cur, exists := state.Slots[key]; exists && cur.InstanceID == instanceID {
					delete(state.Slots, key)
					return true, nil
				}
				return false, nil
			}
		}
		state.Slots[key] = ClaimRecord{
			Slot:       slot,
			InstanceID: instanceID,
			BootID:     c.bootID,
			IPv4:       ipv4,
			Colo:       colo,
			Loc:        loc,
			Endpoint:   endpoint,
			BindIP:     bindIP,
			UpdatedAt:  now,
			ExpiresAt:  now + int64(ttl.Seconds()),
		}
		ok = true
		return true, nil
	})
	return ok, conflictSlot, err
}

func (c *ClaimCoordinator) Release(slot int, instanceID string) error {
	key := strconv.Itoa(slot)
	return c.withLock(func(state *claimsFile, _ int64) (bool, error) {
		if rec, exists := state.Slots[key]; exists && rec.InstanceID == instanceID {
			delete(state.Slots, key)
			return true, nil
		}
		return false, nil
	})
}
