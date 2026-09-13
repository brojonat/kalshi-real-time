# The Bayesian worker: a batch job, not a service.
#
# No HTTP server, no Kalshi credentials, no knowledge of the exchange. It reads
# a job file, fits, posts the result, and forgets. See CONTRACT.md.
FROM python:3.12-slim

# g++ is not optional. Without it PyTensor prints one WARNING and falls back to
# a pure-Python backend that is ~200x slower -- the same ladder goes from
# seconds to many minutes, with no error and no obvious cause.
RUN apt-get update \
    && apt-get install -y --no-install-recommends g++ \
    && rm -rf /var/lib/apt/lists/*

# --only-binary keeps this honest: pymc's stack (pytensor, numba, llvmlite)
# builds from source for tens of minutes when a wheel is missing, and fails
# outright on some platforms. Better to break the build than to ship a mystery.
RUN pip install --no-cache-dir --only-binary=:all: \
      "pymc~=5.0" "httpx~=0.27" "scipy~=1.13" \
    && python -c "import pymc, arviz, scipy, httpx; print('worker deps ok')"

WORKDIR /app
COPY fit.py .

# Do NOT set PYTENSOR_FLAGS=cxx= here -- it disables the C backend that g++ was
# installed for.
ENV WORKDIR=/workdir \
    SERVER_URL=http://localhost:8080 \
    DRAWS=500 TUNE=500 CHAINS=2

ENTRYPOINT ["python", "fit.py"]
CMD ["--watch"]
