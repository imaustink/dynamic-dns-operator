package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	lookupsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "dynamic_dns_lookups_total",
		Help: "Public address lookups, by record, resolver and result (ok or error).",
	}, []string{"namespace", "record", "resolver", "result"})

	changesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "dynamic_dns_address_changes_total",
		Help: "Times a record's public address changed, its first address included.",
	}, []string{"namespace", "record"})

	readyGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dynamic_dns_record_ready",
		Help: "1 when the record's resolvers reached quorum and its DNSEndpoint holds their answer, else 0.",
	}, []string{"namespace", "record"})
)

func init() {
	metrics.Registry.MustRegister(lookupsTotal, changesTotal, readyGauge)
}
