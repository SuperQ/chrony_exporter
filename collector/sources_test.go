// Copyright Ben Kochie <superq@gmail.com>
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package collector

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"testing"

	"github.com/facebook/time/ntp/chrony"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// fakeSourcesConn answers a 'sources' request with one source and every other
// request with the 'sourcedata' of that source.
type fakeSourcesConn struct {
	t           *testing.T
	sinceSample uint32
	request     chrony.RequestHead
}

func (c *fakeSourcesConn) Write(p []byte) (int, error) {
	return len(p), binary.Read(bytes.NewReader(p), binary.BigEndian, &c.request)
}

func (c *fakeSourcesConn) Read(p []byte) (int, error) {
	head := chrony.ReplyHead{
		Version: 6,
		PKTType: 2, // PKT_TYPE_CMD_REPLY
		Command: c.request.Command,
	}
	var body any
	if c.request.Command == chrony.NewSourcesPacket().Command {
		head.Reply = chrony.RpyNSources
		body = uint32(1)
	} else {
		head.Reply = chrony.RpySourceData
		// Mirrors chrony's RPY_Source_Data.
		body = struct {
			IPAddr         chrony.IPAddr
			Poll           int16
			Stratum        uint16
			State          uint16
			Mode           uint16
			Flags          uint16
			Reachability   uint16
			SinceSample    uint32
			OrigLatestMeas int32
			LatestMeas     int32
			LatestMeasErr  int32
		}{
			IPAddr:      chrony.IPAddr{IP: [16]uint8{192, 0, 2, 1}, Family: chrony.IPAddrInet4},
			SinceSample: c.sinceSample,
		}
	}
	var buf bytes.Buffer
	for _, v := range []any{head, body} {
		if err := binary.Write(&buf, binary.BigEndian, v); err != nil {
			c.t.Fatal(err)
		}
	}
	return copy(p, buf.Bytes()), nil
}

func TestSourcesLastSampleAge(t *testing.T) {
	tests := []struct {
		name        string
		sinceSample uint32
		want        []float64
	}{
		{name: "sampled", sinceSample: 13, want: []float64{13}},
		// chronyd has no sample yet: no last_sample_age_seconds
		{name: "never sampled", sinceSample: 0xFFFFFFFF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &chrony.Client{Connection: &fakeSourcesConn{t: t, sinceSample: tt.sinceSample}}
			e := Exporter{logger: slog.New(slog.DiscardHandler)}

			ch := make(chan prometheus.Metric, 32)
			if err := e.getSourcesMetrics(e.logger, ch, client, false); err != nil {
				t.Fatalf("getSourcesMetrics: %v", err)
			}
			close(ch)

			total := 0
			var got []float64
			for m := range ch {
				total++
				if m.Desc() != sourcesLastRx.desc {
					continue
				}
				var pb dto.Metric
				if err := m.Write(&pb); err != nil {
					t.Fatal(err)
				}
				got = append(got, pb.GetGauge().GetValue())
			}
			if total == 0 {
				t.Fatal("got no metrics for the source")
			}
			if len(got) != len(tt.want) || (len(got) == 1 && got[0] != tt.want[0]) {
				t.Errorf("last_sample_age_seconds = %v, want %v", got, tt.want)
			}
		})
	}
}
