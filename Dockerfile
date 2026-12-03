# Cloud Run image: the Go service plus Python Beancount (bean-check), pg_dump for the nightly jobs and
# poppler (pdftotext, pdftocairo) for PDF statements.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/moneyctl ./cmd/moneyctl

FROM python:3.12-slim-bookworm
# pg_dump must be at least the server's major version (Neon runs 16/17), so take it from PGDG.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl gnupg \
 && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc | gpg --dearmor -o /usr/share/keyrings/pgdg.gpg \
 && echo "deb [signed-by=/usr/share/keyrings/pgdg.gpg] http://apt.postgresql.org/pub/repos/apt bookworm-pgdg main" > /etc/apt/sources.list.d/pgdg.list \
 && apt-get update && apt-get install -y --no-install-recommends postgresql-client-17 poppler-utils \
 && apt-get purge -y curl gnupg && apt-get autoremove -y && rm -rf /var/lib/apt/lists/*
COPY requirements-books.txt /app/
RUN pip install --no-cache-dir -r /app/requirements-books.txt
COPY backend/books/beancheck.py /app/beancheck.py
COPY --from=build /out/server /out/moneyctl /app/
RUN useradd --system --uid 10001 app
USER app
ENV PORT=8080 BEANCHECK_CMD="python3 /app/beancheck.py"
EXPOSE 8080
ENTRYPOINT ["/app/server"]
