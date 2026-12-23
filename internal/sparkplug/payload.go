package sparkplug

import (
	"time"

	"github.com/fgjcarlos/lgb/internal/cov"
	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

// TagDef defines a PLC tag to Sparkplug metric mapping.
type TagDef struct {
	Name          string
	SparkplugType string
}

// TagUpdate represents a single tag read from a PLC scan tick.
// Quality mirrors plc.TagUpdate.Quality: "bad" is encoded as a null metric. The zero value "" is treated as "good" (backward compatible).
type TagUpdate struct {
	PLCName   string
	Tag       string
	Value     any
	Timestamp time.Time
	Quality   string
	// Deadband is the tag's change-on-value deadband (#60), used only when
	// the edge node has ChangeOnValue enabled.
	Deadband cov.Deadband
}

// rebirthMetric is the NCMD a host sends to request new births. Every NBIRTH
// must announce it.
const rebirthMetric = "Node Control/Rebirth"

// BuildNBIRTH produces the Sparkplug B NBIRTH payload: the bdSeq of the current
// session and the rebirth control. The metrics of each PLC go in its DBIRTH.
// The sequence tracker is reset and advanced, so seq=0 as the spec requires.
func BuildNBIRTH(seq *SeqTracker, bdSeq uint64) ([]byte, error) {
	seq.Reset()
	seqVal := seq.Next()
	now := time.Now()
	rebirth, err := EncodeMetric(rebirthMetric, false, now)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&pb.Payload{
		Timestamp: uint64Ptr(uint64(now.UnixMilli())),
		Seq:       &seqVal,
		Metrics:   []*pb.Payload_Metric{bdSeqMetric(bdSeq, now), rebirth},
	})
}

// BuildNDEATH produces the NDEATH payload with a single bdSeq metric, which
// ties it to the NBIRTH of the same session.
func BuildNDEATH(bdSeq uint64) ([]byte, error) {
	now := time.Now()
	return proto.Marshal(&pb.Payload{
		Timestamp: uint64Ptr(uint64(now.UnixMilli())),
		Metrics:   []*pb.Payload_Metric{bdSeqMetric(bdSeq, now)},
	})
}

func bdSeqMetric(bdSeq uint64, ts time.Time) *pb.Payload_Metric {
	return &pb.Payload_Metric{
		Name:      strPtr("bdSeq"),
		Datatype:  uint32Ptr(dtInt64),
		Timestamp: uint64Ptr(uint64(ts.UnixMilli())),
		Value:     &pb.Payload_Metric_LongValue{LongValue: bdSeq},
	}
}

// BuildDBIRTH produces a DBIRTH payload with every tag of a device: its current
// value, or null when values has none or its quality is bad.
func BuildDBIRTH(tags []TagDef, values map[string]TagUpdate, seq uint64) ([]byte, error) {
	now := time.Now()
	payload := &pb.Payload{
		Timestamp: uint64Ptr(uint64(now.UnixMilli())),
		Seq:       &seq,
	}
	for _, tag := range tags {
		u, ok := values[tag.Name]
		if !ok {
			u.Timestamp = now
		}
		m, err := tagMetric(tag, u)
		if err != nil {
			return nil, err
		}
		payload.Metrics = append(payload.Metrics, m)
	}
	return proto.Marshal(payload)
}

// BuildDDATA produces a DDATA payload with one tag update.
func BuildDDATA(tag TagDef, u TagUpdate, seq uint64) ([]byte, error) {
	m, err := tagMetric(tag, u)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&pb.Payload{
		Timestamp: uint64Ptr(uint64(time.Now().UnixMilli())),
		Seq:       &seq,
		Metrics:   []*pb.Payload_Metric{m},
	})
}

// tagMetric encodes the value of a tag. Without a good value the metric is null
// (is_null, no value) and keeps the configured datatype (R70-2).
func tagMetric(tag TagDef, u TagUpdate) (*pb.Payload_Metric, error) {
	if u.Value != nil && u.Quality != "bad" {
		return EncodeMetric(tag.Name, u.Value, u.Timestamp)
	}
	isNull := true
	return &pb.Payload_Metric{
		Name:      strPtr(tag.Name),
		Datatype:  uint32Ptr(sparkplugTypeToDataType(tag.SparkplugType)),
		Timestamp: uint64Ptr(uint64(u.Timestamp.UnixMilli())),
		IsNull:    &isNull,
	}, nil
}

// BuildDDEATH produces a DDEATH payload with empty metrics.
func BuildDDEATH(deviceID string, seq uint64) ([]byte, error) {
	now := uint64(time.Now().UnixMilli())
	payload := &pb.Payload{
		Timestamp: &now,
		Seq:       &seq,
	}
	return proto.Marshal(payload)
}

func strPtr(s string) *string { return &s }

var sparkplugTypeMap = map[string]uint32{
	"Boolean": dtBoolean,
	"Int8":    dtInt8, "Int16": dtInt16, "Int32": dtInt32, "Int64": dtInt64,
	"UInt8": dtUInt8, "UInt16": dtUInt16, "UInt32": dtUInt32, "UInt64": dtUInt64,
	"Float": dtFloat, "Double": dtDouble, "String": dtString,
}

func sparkplugTypeToDataType(typeName string) uint32 {
	if dt, ok := sparkplugTypeMap[typeName]; ok {
		return dt
	}
	return 0
}
