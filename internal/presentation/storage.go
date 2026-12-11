package presentation

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultReserve is the free space a room keeps unless set otherwise.
const DefaultReserve int64 = 1 << 30

// maxReserve bounds the reserve (a terabyte).
const maxReserve int64 = 1 << 40

// FreeFunc returns the free and total bytes of the filesystem holding dir.
type FreeFunc func(dir string) (free, total int64, err error)

// diskFree is the default FreeFunc.
func diskFree(dir string) (int64, int64, error) {
	var st unix.Statfs_t
	// The folder may not exist yet: its parent is on the same disk.
	if err := unix.Statfs(dir, &st); err != nil {
		if err := unix.Statfs(filepath.Dir(dir), &st); err != nil {
			return 0, 0, err
		}
	}
	bs := int64(st.Bsize)
	return int64(st.Bavail) * bs, int64(st.Blocks) * bs, nil
}

// Storage is the media folder's use of the disk.
type Storage struct {
	Used    int64 `json:"used"`    // by pictures and videos
	Free    int64 `json:"free"`    // on the disk
	Total   int64 `json:"total"`   // the disk's size
	Reserve int64 `json:"reserve"` // kept free: downloads stop short of it
}

// Reserve returns the free space the room keeps.
func (p *Player) Reserve() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reserveLocked()
}

func (p *Player) reserveLocked() int64 {
	if p.local.Reserve != nil {
		return *p.local.Reserve
	}
	return DefaultReserve
}

// SetReserve sets the free space the room keeps, in bytes, and rechecks
// what to download.
func (p *Player) SetReserve(b int64) error {
	if b < 0 || b > maxReserve {
		return fmt.Errorf("keep free must be between 0 and %d GB", maxReserve>>30)
	}
	p.mu.Lock()
	p.local.Reserve = &b
	err := p.saveLocalLocked()
	p.mu.Unlock()
	p.poke()
	return err
}

// room reports whether size more bytes leave the reserve free. A disk
// that can't be read counts as having room.
func (p *Player) room(size int64) bool {
	free, _, err := p.opt.Free(p.opt.Dir)
	if err != nil {
		return true
	}
	return free-size >= p.Reserve()
}

// storageLocked measures the media folder and the disk.
func (p *Player) storageLocked() Storage {
	st := Storage{Reserve: p.reserveLocked()}
	for _, path := range p.have {
		if fi, err := os.Stat(path); err == nil {
			st.Used += fi.Size()
		}
	}
	if free, total, err := p.opt.Free(p.opt.Dir); err == nil {
		st.Free, st.Total = free, total
	}
	return st
}

// orderLocked returns the orchestrator's presentations in the order their
// media is downloaded: what plays now, then what the schedule plays next
// (in order), then what plays outside the schedule, then the rest (sent
// ahead of time).
func (p *Player) orderLocked(now time.Time) []Presentation {
	rank := map[string]int{}
	add := func(id string) {
		if _, ok := rank[id]; !ok && id != "" {
			rank[id] = len(rank)
		}
	}
	add(p.currentIDLocked(now))
	t := now
	for range 50 {
		at, id, ok := p.set.nextChange(t)
		if !ok {
			break
		}
		add(id)
		t = at
	}
	add(p.set.Playing)
	out := append([]Presentation(nil), p.set.Presentations...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, iok := rank[out[i].ID]
		rj, jok := rank[out[j].ID]
		switch {
		case iok && jok:
			return ri < rj
		default:
			return iok && !jok
		}
	})
	return out
}

// GB formats bytes for people: "1.2 GB", "350 MB".
func GB(b int64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%d MB", (b+1<<19)>>20)
}
