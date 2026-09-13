# The analytics sink: a batch job, not a service.
#
# No HTTP server, no Kalshi credentials. It reads NDJSON batches from the shared
# spool and loads them into DuckLake.
FROM python:3.12-slim

RUN pip install --no-cache-dir --only-binary=:all: "duckdb~=1.1" \
    && python -c "import duckdb; duckdb.connect().execute('INSTALL ducklake'); print('duckdb ok')"

WORKDIR /app
COPY load.py .

ENV ANALYTICS_WORKDIR=/workdir/analytics \
    LAKE_CATALOG=ducklake:/lake/analytics.ducklake \
    LAKE_DATA_PATH=/lake/data/

ENTRYPOINT ["python", "load.py"]
CMD ["--watch"]
