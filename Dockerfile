FROM golang:1.23 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /server ./cmd/server \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /seed ./cmd/seed

FROM alpine:3.20
COPY --from=build /server /seed /
COPY db/schema.sql /db/schema.sql
COPY docker-entrypoint.sh /docker-entrypoint.sh
ENV SCHEMA_PATH=/db/schema.sql
EXPOSE 8000
ENTRYPOINT ["/docker-entrypoint.sh"]
