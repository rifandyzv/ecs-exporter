package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/alibabacloud-go/ecs-20140526/v7/client"
	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	defaultPort          = "9118"
	defaultRegion        = "ap-southeast-5"
	defaultScrapeTimeout = 5 * time.Minute
)

var (
	ecsEventTotal = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "ecs_event_total",
			Help: "Total number of ECS events per instance and status.",
		},
		[]string{"instance_id", "event_type", "status"},
	)

	ecsEventScheduledTimeSeconds = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "ecs_event_scheduled_time_seconds",
			Help: "Timestamp (Unix) of the scheduled execution time (NotBefore field).",
		},
		[]string{"event_id", "instance_id"},
	)

	ecsEventLastUpdatedTimeSeconds = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "ecs_event_last_updated_time_seconds",
			Help: "Timestamp (Unix) of the last update time (EventPublishTime).",
		},
		[]string{"event_id", "instance_id"},
	)

	ecsExporterErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ecs_exporter_errors_total",
			Help: "Total number of errors encountered by the ECS exporter.",
		},
		[]string{"error_type"},
	)

	ecsLastScrapeTimestamp = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "ecs_exporter_last_scrape_timestamp",
			Help: "Last scrape timestamp.",
		},
	)

	ecsScrapeDurationSeconds = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "ecs_exporter_scrape_duration_seconds",
			Help: "Duration of the last scrape in seconds.",
		},
	)
)

func init() {
	// Register metrics
	prometheus.MustRegister(ecsEventTotal)
	prometheus.MustRegister(ecsEventScheduledTimeSeconds)
	prometheus.MustRegister(ecsEventLastUpdatedTimeSeconds)
	prometheus.MustRegister(ecsExporterErrors)
	prometheus.MustRegister(ecsLastScrapeTimestamp)
	prometheus.MustRegister(ecsScrapeDurationSeconds)
}

type Exporter struct {
	client        *client.Client
	regions       []string
	scrapeTimeout time.Duration
}

func NewExporter() (*Exporter, error) {
	// Get configuration from environment variables
	accessKeyID := os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_ID")
	accessKeySecret := os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET")
	if accessKeyID == "" || accessKeySecret == "" {
		return nil, fmt.Errorf("ALIBABA_CLOUD_ACCESS_KEY_ID and ALIBABA_CLOUD_ACCESS_KEY_SECRET must be set")
	}

	regionStr := os.Getenv("ALIBABA_CLOUD_REGIONS")
	if regionStr == "" {
		regionStr = defaultRegion
	}

	regions := []string{regionStr}

	scrapeTimeout := defaultScrapeTimeout
	if timeoutStr := os.Getenv("SCRAPE_TIMEOUT"); timeoutStr != "" {
		if timeout, err := strconv.Atoi(timeoutStr); err == nil {
			scrapeTimeout = time.Duration(timeout) * time.Second
		}
	}

	// Create Alibaba Cloud client
	config := &openapi.Config{
		AccessKeyId:     tea.String(accessKeyID),
		AccessKeySecret: tea.String(accessKeySecret),
		RegionId:        tea.String(regions[0]),
	}

	ecsClient, err := client.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create ECS client: %v", err)
	}

	return &Exporter{
		client:        ecsClient,
		regions:       regions,
		scrapeTimeout: scrapeTimeout,
	}, nil
}

func (e *Exporter) collectMetrics() error {
	start := time.Now()
	defer func() {
		ecsScrapeDurationSeconds.Set(time.Since(start).Seconds())
		ecsLastScrapeTimestamp.Set(float64(time.Now().Unix()))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), e.scrapeTimeout)
	defer cancel()

	// Clear previous metrics
	ecsEventTotal.Reset()
	ecsEventScheduledTimeSeconds.Reset()
	ecsEventLastUpdatedTimeSeconds.Reset()

	for _, region := range e.regions {
		if err := e.collectMetricsForRegion(ctx, region); err != nil {
			ecsExporterErrors.WithLabelValues("collection_error").Inc()
			log.Printf("Error collecting metrics for region %s: %v", region, err)
		}
	}

	return nil
}

func (e *Exporter) collectMetricsForRegion(ctx context.Context, region string) error {
	// Create request for DescribeInstanceHistoryEvents
	request := &client.DescribeInstanceHistoryEventsRequest{
		RegionId:   tea.String(region),
		PageSize:   tea.Int32(50), // Start with a reasonable page size
		PageNumber: tea.Int32(1),
	}

	// For simplicity in this implementation, we're not doing pagination
	// A production implementation would handle pagination properly

	response, err := e.client.DescribeInstanceHistoryEvents(request)
	if err != nil {
		return fmt.Errorf("failed to describe instance history events: %v", err)
	}

	if response.Body == nil || response.Body.InstanceSystemEventSet == nil {
		return nil // No events found
	}

	// Process events
	for _, event := range response.Body.InstanceSystemEventSet.InstanceSystemEventType {
		if event == nil {
			continue
		}

		instanceID := ""
		eventType := ""
		status := ""
		eventID := ""
		notBefore := ""
		eventPublishTime := ""

		if event.InstanceId != nil {
			instanceID = *event.InstanceId
		}

		if event.EventType != nil && event.EventType.Name != nil {
			eventType = *event.EventType.Name
		}

		if event.EventCycleStatus != nil && event.EventCycleStatus.Name != nil {
			status = *event.EventCycleStatus.Name
		}

		if event.EventId != nil {
			eventID = *event.EventId
		}

		if event.NotBefore != nil {
			notBefore = *event.NotBefore
		}

		if event.EventPublishTime != nil {
			eventPublishTime = *event.EventPublishTime
		}

		// Update metrics
		ecsEventTotal.WithLabelValues(instanceID, eventType, status).Inc()

		// Parse and set scheduled time
		if notBefore != "" {
			if t, err := time.Parse(time.RFC3339, notBefore); err == nil {
				ecsEventScheduledTimeSeconds.WithLabelValues(eventID, instanceID).Set(float64(t.Unix()))
			}
		}

		// Parse and set last updated time
		if eventPublishTime != "" {
			if t, err := time.Parse(time.RFC3339, eventPublishTime); err == nil {
				ecsEventLastUpdatedTimeSeconds.WithLabelValues(eventID, instanceID).Set(float64(t.Unix()))
			}
		}
	}

	return nil
}

func main() {
	log.Println("Starting ECS Events Exporter")

	// Create exporter
	exporter, err := NewExporter()
	if err != nil {
		log.Fatalf("Failed to create exporter: %v", err)
	}

	// Get port from environment variable or use default
	port := os.Getenv("EXPORTER_PORT")
	if port == "" {
		port = defaultPort
	}

	// Start metrics collection in a goroutine
	go func() {
		// Initial collection
		if err := exporter.collectMetrics(); err != nil {
			log.Printf("Error during initial metrics collection: %v", err)
		}

		// Set up periodic collection
		scrapeInterval := defaultScrapeTimeout
		if intervalStr := os.Getenv("SCRAPE_INTERVAL"); intervalStr != "" {
			if interval, err := strconv.Atoi(intervalStr); err == nil {
				scrapeInterval = time.Duration(interval) * time.Second
			}
		}

		ticker := time.NewTicker(scrapeInterval)
		defer ticker.Stop()

		for range ticker.C {
			if err := exporter.collectMetrics(); err != nil {
				log.Printf("Error during metrics collection: %v", err)
			}
		}
	}()

	// Expose the registered metrics via HTTP
	http.Handle("/metrics", promhttp.Handler())
	log.Printf("Exporter listening on port %s", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}