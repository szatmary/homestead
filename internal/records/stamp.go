package records

import (
	"errors"
	"fmt"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
)

// EncodeStamp returns the wire form of s.
func EncodeStamp(s hlc.Stamp) *pb.Stamp {
	return &pb.Stamp{Wall: s.Wall, Counter: s.Counter, Node: s.Node[:]}
}

// DecodeStamp returns the stamp that m carries, which must be one a write
// carries: neither the zero stamp nor one whose node is the nil UUID.
func DecodeStamp(m *pb.Stamp) (hlc.Stamp, error) {
	if m == nil {
		return hlc.Stamp{}, errors.New("no stamp")
	}
	node, err := uuid.FromBytes(m.GetNode())
	if err != nil {
		return hlc.Stamp{}, fmt.Errorf("stamp node: %w", err)
	}
	s := hlc.Stamp{Wall: m.GetWall(), Counter: m.GetCounter(), Node: node}
	switch {
	case s.IsZero():
		return hlc.Stamp{}, errors.New("the zero stamp, which no write carries")
	case node == uuid.Nil:
		return hlc.Stamp{}, errors.New("stamp node is the nil UUID, which names no node")
	}
	return s, nil
}
