#!/usr/bin/env python3
"""
Alibaba Cloud System Events Prometheus Exporter
Exports system events from Alibaba Cloud CloudMonitor as Prometheus metrics
"""

import os
import json
import time
import logging
from datetime import datetime, timedelta
from typing import List, Dict, Any
from threading import Lock

from prometheus_client import start_http_server, Gauge, Counter, Enum
import aliyunsdkcore.acs_exception.exceptions
from aliyunsdkcore.client import AcsClient
from aliyunsdkcms.request.v20190101 import DescribeSystemEventAttributeRequest

# Configure logging
logging.basicConfig(level=logging.INFO)
logger = logging.getLogger(__name__)

class AlibabaCloudEventsExporter:
    def __init__(self):
        # Configuration from environment variables
        self.access_key_id = os.getenv('ALIBABA_CLOUD_ACCESS_KEY_ID')
        self.access_key_secret = os.getenv('ALIBABA_CLOUD_ACCESS_KEY_SECRET')
        self.region_id = os.getenv('ALIBABA_CLOUD_REGION_ID', 'cn-hangzhou')
        self.port = int(os.getenv('EXPORTER_PORT', '9101'))
        self.scrape_interval = int(os.getenv('SCRAPE_INTERVAL', '300'))  # 5 minutes default
        
        # Validate required configuration
        if not all([self.access_key_id, self.access_key_secret]):
            raise ValueError("ALIBABA_CLOUD_ACCESS_KEY_ID and ALIBABA_CLOUD_ACCESS_KEY_SECRET must be set")
        
        # Initialize Alibaba Cloud client
        self.client = AcsClient(
            self.access_key_id,
            self.access_key_secret,
            self.region_id
        )
        
        # Prometheus metrics
        self.events_gauge = Gauge(
            'alibabacloud_system_events_total',
            'Total number of system events by type and level',
            ['event_name', 'level', 'status', 'resource_type']
        )
        
        self.event_details = Gauge(
            'alibabacloud_system_event_details',
            'Detailed system event information',
            ['event_id', 'event_name', 'level', 'status', 'resource_id', 'message']
        )
        
        self.last_scrape_timestamp = Gauge(
            'alibabacloud_events_exporter_last_scrape_timestamp',
            'Last scrape timestamp'
        )
        
        self.scrape_duration = Gauge(
            'alibabacloud_events_exporter_scrape_duration_seconds',
            'Duration of the last scrape in seconds'
        )
        
        self.errors_total = Counter(
            'alibabacloud_events_exporter_errors_total',
            'Total number of errors encountered',
            ['error_type']
        )
        
        self.lock = Lock()

    def get_system_events_history(self, hours_back: int = 24) -> List[Dict]:
        """
        Get system events history from the last N hours
        """
        try:
            request = DescribeSystemEventAttributeRequest.DescribeSystemEventAttributeRequest()
            
            # Set only the level parameter as in the official example
            request.set_Level('CRITICAL')
            
            response = self.client.do_action_with_exception(request)
            result = json.loads(response.decode('utf-8'))
            
            if result.get('Success', False):
                return result.get('EventList', {}).get('SystemEvent', [])
            else:
                logger.error(f"API call failed: {result.get('Message', 'Unknown error')}")
                self.errors_total.labels(error_type='api_call').inc()
                return []
                
        except aliyunsdkcore.acs_exception.exceptions.ClientException as e:
            logger.error(f"Client error: {e}")
            self.errors_total.labels(error_type='client_exception').inc()
            return []
        except aliyunsdkcore.acs_exception.exceptions.ServerException as e:
            logger.error(f"Server error: {e}")
            self.errors_total.labels(error_type='server_exception').inc()
            return []
        except Exception as e:
            logger.error(f"Unexpected error: {e}")
            self.errors_total.labels(error_type='unexpected').inc()
            return []

    def get_system_event_details(self, event_id: str) -> Dict:
        """
        Get detailed information about a specific system event
        """
        try:
            request = DescribeSystemEventAttributeRequest.DescribeSystemEventAttributeRequest()
            request.set_EventId(event_id)
            
            response = self.client.do_action_with_exception(request)
            result = json.loads(response.decode('utf-8'))
            
            if result.get('Success', False):
                events = result.get('EventList', {}).get('SystemEvent', [])
                return events[0] if events else {}
            else:
                logger.error(f"Failed to get event details: {result.get('Message', 'Unknown error')}")
                self.errors_total.labels(error_type='event_details').inc()
                return {}
                
        except Exception as e:
            logger.error(f"Error getting event details: {e}")
            self.errors_total.labels(error_type='event_details_exception').inc()
            return {}

    def process_events(self, events: List[Dict]) -> None:
        """
        Process events and update Prometheus metrics
        """
        # Clear previous metrics
        self.events_gauge.clear()
        self.event_details.clear()
        
        # Count events by type
        event_counts = {}
        
        for event in events:
            try:
                event_id = event.get('EventId', '')
                event_name = event.get('EventName', 'unknown')
                level = event.get('Level', 'unknown')
                status = event.get('Status', 'unknown')
                
                # Parse resource information
                resource_type = 'unknown'
                resource_id = 'unknown'
                try:
                    resources = json.loads(event.get('Resource', '[]'))
                    if resources:
                        resource = resources[0]
                        resource_id = resource.get('instanceId', resource.get('resourceId', 'unknown'))
                        # Infer resource type from resource ID or event name
                        if resource_id.startswith('i-'):
                            resource_type = 'ecs'
                        elif resource_id.startswith('r-'):
                            resource_type = 'rds'
                        elif resource_id.startswith('lb-'):
                            resource_type = 'slb'
                        else:
                            resource_type = 'other'
                except json.JSONDecodeError:
                    pass
                
                # Update event counts
                key = (event_name, level, status, resource_type)
                event_counts[key] = event_counts.get(key, 0) + 1
                
                # Get detailed event information for specific metrics
                if level in ['CRITICAL', 'WARN']:  # Only track critical/warning events in detail
                    event_details = self.get_system_event_details(event_id)
                    if event_details:
                        try:
                            content = json.loads(event_details.get('Content', '{}'))
                            message = content.get('message', 'No message')
                        except json.JSONDecodeError:
                            message = event_details.get('Content', 'No content')
                        
                        # Sanitize labels (remove problematic characters)
                        safe_message = message[:100] if message else 'no_message'  # Limit length
                        safe_message = ''.join(c for c in safe_message if c.isalnum() or c in ' _-.')
                        
                        self.event_details.labels(
                            event_id=event_id[:20],  # Limit ID length
                            event_name=event_name,
                            level=level,
                            status=status,
                            resource_id=resource_id[:30],  # Limit resource ID length
                            message=safe_message
                        ).set(1)
                        
            except Exception as e:
                logger.error(f"Error processing event {event.get('EventId', 'unknown')}: {e}")
                self.errors_total.labels(error_type='processing').inc()
        
        # Update gauge metrics
        for (event_name, level, status, resource_type), count in event_counts.items():
            self.events_gauge.labels(
                event_name=event_name,
                level=level,
                status=status,
                resource_type=resource_type
            ).set(count)

    def collect_metrics(self) -> None:
        """
        Main collection function
        """
        start_time = time.time()
        
        try:
            logger.info("Starting metrics collection...")
            
            # Get events from last 24 hours
            events = self.get_system_events_history(hours_back=24)
            logger.info(f"Found {len(events)} system events")
            
            # Process events
            self.process_events(events)
            
            # Update metadata metrics
            self.last_scrape_timestamp.set(time.time())
            self.scrape_duration.set(time.time() - start_time)
            
            logger.info("Metrics collection completed successfully")
            
        except Exception as e:
            logger.error(f"Error during metrics collection: {e}")
            self.errors_total.labels(error_type='collection').inc()

    def run(self) -> None:
        """
        Start the exporter
        """
        logger.info(f"Starting Alibaba Cloud Events Exporter on port {self.port}")
        
        # Start HTTP server for Prometheus metrics
        start_http_server(self.port)
        logger.info(f"Prometheus metrics available at http://localhost:{self.port}/metrics")
        
        # Initial collection
        self.collect_metrics()
        
        # Periodic collection
        while True:
            time.sleep(self.scrape_interval)
            self.collect_metrics()

def main():
    try:
        exporter = AlibabaCloudEventsExporter()
        exporter.run()
    except KeyboardInterrupt:
        logger.info("Exporter stopped by user")
    except Exception as e:
        logger.error(f"Exporter failed: {e}")
        raise

if __name__ == '__main__':
    main()
