FROM python:3.9-slim

WORKDIR /app

COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY alibabacloud_events_exporter.py .

EXPOSE 9101

CMD ["python", "alibabacloud_events_exporter.py"]
