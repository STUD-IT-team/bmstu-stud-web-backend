FROM postgres:18.7-bookworm@sha256:d61945156bb80d74caf2b77220d826eca2c1bc4e28fc8d9a4b3b7addd490ad3d
RUN apt-get update && apt-get install -y --no-install-recommends python3-venv ca-certificates && \
    python3 -m venv /opt/venv && rm -rf /var/lib/apt/lists/*
ENV PATH="/opt/venv/bin:${PATH}" PYTHONDONTWRITEBYTECODE=1
WORKDIR /tool
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY *.py .
USER postgres
ENTRYPOINT ["python", "transfer.py"]
