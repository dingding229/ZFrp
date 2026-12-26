package frplog

import "fmt"

// Rank and byte offset are hexadecimal, fixed width and sortable. File rank
// zero is reserved for a stream that has not observed a file yet.
func logPos(rank uint64, off int64) string { return fmt.Sprintf("%016x%016x", rank, off) }

// Position ranks are independent of persistent IDs and cursors. They can be
// renumbered in a new epoch without invalidating the underlying file identity.
type logPositions struct {
	epoch, idEpoch string
	next           uint64
	ranks          map[uint64]uint64
}

func (p *logPositions) assign(s *snapshot) {
	reset := p.idEpoch != "" && p.idEpoch != s.epoch
	last, next := uint64(0), p.next
	if !reset {
		for _, f := range s.files {
			rank := p.ranks[f.Number]
			if rank == 0 {
				next++
				rank = next
			}
			if rank <= last {
				reset = true
				break
			}
			last = rank
		}
	}
	if reset || p.epoch == "" {
		p.epoch = randomEpoch()
	}
	if reset {
		p.ranks = nil
		p.next = 0
	}
	ranks := make(map[uint64]uint64, len(s.files))
	for _, f := range s.files {
		rank := p.ranks[f.Number]
		if rank == 0 {
			p.next++
			rank = p.next
		}
		f.rank = rank
		ranks[f.Number] = rank
	}
	p.ranks, p.idEpoch = ranks, s.epoch
	s.posEpoch = p.epoch
}
