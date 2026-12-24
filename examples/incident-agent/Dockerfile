# Build from the repo root: docker build -f examples/incident-agent/Dockerfile .
FROM python:3.12-slim-bookworm@sha256:632b142d1919e68b62ff253ce73cec78dc0ea7ae7809f096f50e36311ac3d0b2
WORKDIR /app
COPY python /src/python
RUN pip install --no-cache-dir /src/python
COPY examples/incident-agent/agent.py .
ENV PYTHONUNBUFFERED=1
CMD ["python", "agent.py"]
