package main

import (
	"sort"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/billing"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// aa09MetricNames is every metric AA09 adds or re-declares.
var aa09MetricNames = []string{
	"mm_conversion_jobs_total",
	"mm_jobs_overdue",
	"mm_job_oldest_processing_seconds",
	"mm_gpu_queue_depth",
	"mm_billing_webhook_unprocessed",
	"mm_billing_webhook_failures_total",
	"mm_assistant_spend_usd",
	"mm_assistant_spend_cap_usd",
	"mm_burst_spend_usd",
	"mm_burst_spend_cap_usd",
	"mm_burst_instance_oldest_seconds",
	"mm_burst_orphan_instances",
	"mm_worker_last_success_timestamp_seconds",
	"mm_worker_interval_seconds",
}

// AA09: the real registry satisfies the consumer interfaces, every new metric is
// registered and gathers once touched, labels are the closed sets, and a nil
// registry never panics.
func TestNewMetricsRegisteredAndNilSafe(t *testing.T) {
	reg := metrics.New()
	var _ billing.Metrics = reg
	var _ services.JobOutcomeCounter = reg

	reg.ConversionJob(services.FamilyVideo, "failed")
	reg.SetJobsOverdue(services.JobFamilies, map[string]int{services.FamilyAI: 2})
	reg.SetJobOldestProcessing(42)
	reg.SetGPUQueueDepth(3)
	reg.SetBillingWebhookUnprocessed(1)
	reg.BillingWebhookFailure(billing.EventInvoicePaid)
	reg.SetAssistantSpend(1.5, 10)
	reg.SetBurstSpend(2, 20, 25, 250)
	reg.SetBurstInstances(600, 1)
	reg.WorkerSucceeded(metrics.WorkerCleanup)
	reg.SetWorkerInterval(metrics.WorkerCleanup, 15*time.Minute)

	fams, err := reg.Reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string][]string{}
	for _, f := range fams {
		var names []string
		if ms := f.GetMetric(); len(ms) > 0 {
			for _, l := range ms[0].GetLabel() {
				names = append(names, l.GetName())
			}
		}
		labels[f.GetName()] = names
	}
	want := map[string][]string{
		"mm_conversion_jobs_total": {"family", "status"}, "mm_jobs_overdue": {"family"},
		"mm_job_oldest_processing_seconds": nil, "mm_gpu_queue_depth": {"gpu"},
		"mm_billing_webhook_unprocessed": nil, "mm_billing_webhook_failures_total": {"type"},
		"mm_assistant_spend_usd": {"window"}, "mm_assistant_spend_cap_usd": nil,
		"mm_burst_spend_usd": {"window"}, "mm_burst_spend_cap_usd": {"window"},
		"mm_burst_instance_oldest_seconds": nil, "mm_burst_orphan_instances": nil,
		"mm_worker_last_success_timestamp_seconds": {"worker"}, "mm_worker_interval_seconds": {"worker"},
	}
	for _, name := range aa09MetricNames {
		got, ok := labels[name]
		if !ok {
			t.Errorf("%s not registered", name)
			continue
		}
		sort.Strings(got)
		if len(got) != len(want[name]) {
			t.Errorf("%s labels = %v, want %v", name, got, want[name])
			continue
		}
		for i := range got {
			if got[i] != want[name][i] {
				t.Errorf("%s labels = %v, want %v", name, got, want[name])
			}
		}
	}
	for _, f := range fams {
		if f.GetName() == "mm_jobs_overdue" && len(f.GetMetric()) != len(services.JobFamilies) {
			t.Errorf("mm_jobs_overdue has %d series, want one per family (%d)", len(f.GetMetric()), len(services.JobFamilies))
		}
	}

	var nilReg *metrics.Registry
	nilReg.ConversionJob("x", "completed")
	nilReg.SetJobsOverdue(services.JobFamilies, nil)
	nilReg.SetJobOldestProcessing(1)
	nilReg.SetGPUQueueDepth(1)
	nilReg.SetBillingWebhookUnprocessed(1)
	nilReg.BillingWebhookFailure("other")
	nilReg.SetAssistantSpend(1, 1)
	nilReg.SetBurstSpend(1, 1, 1, 1)
	nilReg.SetBurstInstances(1, 1)
	nilReg.WorkerSucceeded(metrics.WorkerCleanup)
	nilReg.SetWorkerInterval(metrics.WorkerCleanup, time.Second)
}
