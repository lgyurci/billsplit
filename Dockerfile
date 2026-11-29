# syntax=docker/dockerfile:1

# ---- build ----
FROM golang:1.27-alpine AS build
WORKDIR /src

COPY go.mod ./
RUN go mod download

COPY . .
# web/, the prompt and the schema are embedded into the binary at build time.
RUN go vet ./... && go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/billsplit .

# ---- runtime ----
FROM alpine:3.22
# ca-certificates: HTTPS to the model API. tzdata: correct local timestamps in logs if TZ is set.
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 billsplit
COPY --from=build /out/billsplit /usr/local/bin/billsplit
# Demo receipt for "-mock testdata/mock_restaurant.json" (UI demo without model calls).
COPY testdata/mock_restaurant.json /app/testdata/mock_restaurant.json
WORKDIR /app

USER billsplit
EXPOSE 8080
# The API key comes from $DEEPINFRA_API_KEY (no key file in the image).
ENTRYPOINT ["billsplit"]
CMD ["-addr", ":8080"]
