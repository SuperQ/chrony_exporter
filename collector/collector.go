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
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/facebook/time/ntp/chrony"
	"github.com/google/uuid"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	namespace = "chrony"
)

var (
	upMetric = typedDesc{
		prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "up"),
			"Whether the chrony server is up.",
			nil,
			nil,
		),
		prometheus.GaugeValue,
	}

	// Globally track scrapes to provide better logging context.
	scrapeID atomic.Uint64
)

// Exporter collects chrony stats from the given server and exports
// them using the prometheus metrics package.
type Exporter struct {
	address string
	timeout time.Duration

	collectSources     bool
	collectSourcestats bool
	collectNtpdata     bool
	collectTracking    bool
	collectServerstats bool
	collectClients     bool
	collectAuthdata    bool
	chmodSocket        bool
	dnsLookups         bool
	sourceNames        bool

	logger *slog.Logger
}

type typedDesc struct {
	desc      *prometheus.Desc
	valueType prometheus.ValueType
}

func (d *typedDesc) mustNewConstMetric(value float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(d.desc, d.valueType, value, labels...)
}

// ChronyCollectorConfig configures the exporter parameters.
type ChronyCollectorConfig struct {
	// Address is the Chrony server UDP command port.
	Address string
	// Timeout configures the socket timeout to the Chrony server.
	Timeout time.Duration

	// ChmodSocket will set the unix datagram socket to mode `0666` when true.
	ChmodSocket bool
	// DNSLookups will reverse resolve IP addresses to names when true.
	DNSLookups bool
	// SourceNames will use the NTP_SOURCE_NAME command to get the name as
	// configured in chrony.conf (same as chronyc -N). When false, DNSLookups
	// controls whether reverse DNS is used.
	SourceNames bool

	// CollectSources will configure the exporter to collect `chronyc sources`.
	CollectSources bool
	// CollectSourcestats will configure the exporter to collect `chronyc sourcestats`.
	CollectSourcestats bool
	// CollectNtpData will configure the exporter to extend sources info with `chronyc ntpdata`
	CollectNtpdata bool
	// CollectTracking will configure the exporter to collect `chronyc tracking`.
	CollectTracking bool
	// CollectServerstats will configure the exporter to collect `chronyc serverstats`.
	CollectServerstats bool
	// CollectClients will configure the exporter to collect `chronyc clients`.
	CollectClients bool
	// CollectAuthdata will configure the exporter to collect `chronyc authdata`.
	CollectAuthdata bool
}

func NewExporter(conf ChronyCollectorConfig, logger *slog.Logger) Exporter {
	return Exporter{
		address: conf.Address,
		timeout: conf.Timeout,

		collectSources:     conf.CollectSources,
		collectSourcestats: conf.CollectSourcestats,
		collectNtpdata:     conf.CollectNtpdata,
		collectTracking:    conf.CollectTracking,
		collectServerstats: conf.CollectServerstats,
		collectClients:     conf.CollectClients,
		collectAuthdata:    conf.CollectAuthdata,
		chmodSocket:        conf.ChmodSocket,
		dnsLookups:         conf.DNSLookups,
		sourceNames:        conf.SourceNames,

		logger: logger,
	}
}

// Describe implements prometheus.Collector.
func (e Exporter) Describe(_ chan<- *prometheus.Desc) {
}

func (e Exporter) dial() (net.Conn, func(), error) {
	if remote, ok := strings.CutPrefix(e.address, "unix://"); ok {
		base, _ := path.Split(remote)
		local := path.Join(base, fmt.Sprintf("chrony_exporter.%s.sock", uuid.New()))
		conn, err := net.DialUnix("unixgram",
			&net.UnixAddr{Name: local, Net: "unixgram"},
			&net.UnixAddr{Name: remote, Net: "unixgram"},
		)
		if err != nil {
			return nil, func() { os.Remove(local) }, err
		}
		if e.chmodSocket {
			if err := os.Chmod(local, 0o666); err != nil {
				return nil, func() { conn.Close(); os.Remove(local) }, err
			}
		}
		err = conn.SetDeadline(time.Now().Add(e.timeout))
		if err != nil {
			e.logger.Debug("Couldn't set timeout for socket", "network", "unixgram", "err", err)
		}
		return conn, func() { conn.Close(); os.Remove(local) }, nil
	}

	conn, err := net.DialTimeout("udp", e.address, e.timeout)
	if err != nil {
		return nil, func() {}, err
	}
	if err := conn.SetDeadline(time.Now().Add(e.timeout)); err != nil {
		e.logger.Debug("Couldn't set timeout for socket", "network", "udp", "err", err)
	}
	return conn, func() { conn.Close() }, nil
}

// Collect implements prometheus.Collector.
func (e Exporter) Collect(ch chan<- prometheus.Metric) {
	logger := e.logger.With("scrape_id", scrapeID.Add(1))
	start := time.Now()
	logger.Debug("Scrape starting")
	var up float64
	defer func() {
		logger.Debug("Scrape completed", "seconds", time.Since(start).Seconds())
		ch <- upMetric.mustNewConstMetric(up)
	}()
	conn, cleanup, err := e.dial()
	defer cleanup()
	if err != nil {
		logger.Debug("Couldn't connect to chrony", "address", e.address, "err", err)
		return
	}

	up = 1

	client := chrony.Client{Sequence: 1, Connection: conn}

	if e.collectSources {
		err = e.getSourcesMetrics(logger, ch, &client, e.collectNtpdata)
		if err != nil {
			logger.Debug("Couldn't get sources", "err", err)
			up = 0
		}
	}

	if e.collectSourcestats {
		err = e.getSourcestatsMetrics(logger, ch, &client)
		if err != nil {
			logger.Debug("Couldn't get sourcestats", "err", err)
			up = 0
		}
	}

	if e.collectTracking {
		err = e.getTrackingMetrics(logger, ch, &client)
		if err != nil {
			logger.Debug("Couldn't get tracking", "err", err)
			up = 0
		}
	}

	if e.collectServerstats {
		err = e.getServerstatsMetrics(logger, ch, &client)
		if err != nil {
			logger.Debug("Couldn't get serverstats", "err", err)
			up = 0
		}
	}

	if e.collectClients {
		err = e.getClientsMetrics(logger, ch, &client)
		if err != nil {
			logger.Debug("Couldn't get clients", "err", err)
			up = 0
		}
	}

	if e.collectAuthdata {
		err = e.getAuthdataMetrics(logger, ch, &client)
		if err != nil {
			logger.Debug("Couldn't get authdata", "err", err)
			up = 0
		}
	}
}

func (e Exporter) dnsLookup(logger *slog.Logger, address net.IP) string {
	start := time.Now()
	defer func() {
		logger.Debug("DNS lookup took", "seconds", time.Since(start).Seconds())
	}()
	if !e.dnsLookups {
		return address.String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), e.timeout)
	defer cancel()
	names, err := net.DefaultResolver.LookupAddr(ctx, address.String())
	if err != nil || len(names) < 1 {
		return address.String()
	}
	for i, name := range names {
		names[i] = strings.TrimRight(name, ".")
	}
	sort.Strings(names)
	return strings.Join(slices.Compact(names), ",")
}

// getSourceName returns the source name as configured in chrony.conf.
// It uses the NTP_SOURCE_NAME command (what chronyc -N uses).
// Falls back to IP address string on error.
func (e Exporter) getSourceName(logger *slog.Logger, client *chrony.Client, ipAddr *chrony.IPAddr) string {
	// For reference clocks (IPAddrID), return the RefID
	if ipAddr.Family == chrony.IPAddrID {
		if ip4 := ipAddr.ToNetIP().To4(); ip4 != nil {
			return chrony.RefidToString(binary.BigEndian.Uint32(ip4))
		}
		return ipAddr.String()
	}

	// For NTP sources, query chronyd for the configured name
	packet, err := client.Communicate(chrony.NewNTPSourceNamePacket(ipAddr))
	if err != nil {
		logger.Debug("Failed to get source name, falling back to IP", "address", ipAddr.String(), "err", err)
		return ipAddr.String()
	}

	sourceNameReply, ok := packet.(*chrony.ReplyNTPSourceName)
	if !ok {
		logger.Debug("Unexpected response type for source name", "address", ipAddr.String())
		return ipAddr.String()
	}

	name := sourceNameReply.Name
	if name == "" {
		logger.Debug("Empty source name from chronyd, falling back to IP", "address", ipAddr.String())
		return ipAddr.String()
	}

	return name
}

// resolveSourceName returns the source label based on configuration:
// - If SourceNames is true, use NTP_SOURCE_NAME (chrony.conf name)
// - Else if DNSLookups is true, use reverse DNS (PTR)
// - Else, use IP address string
func (e Exporter) resolveSourceName(logger *slog.Logger, client *chrony.Client, ipAddr *chrony.IPAddr) string {
	if e.sourceNames {
		return e.getSourceName(logger, client, ipAddr)
	}
	if e.dnsLookups {
		return e.dnsLookup(logger, ipAddr.ToNetIP())
	}
	return ipAddr.String()
}
