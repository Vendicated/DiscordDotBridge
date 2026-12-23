FROM docker.io/library/golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /dotbridge . && mkdir /data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /dotbridge /usr/local/bin/dotbridge
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
WORKDIR /data
ENV DOTBRIDGE_LISTEN=:8787
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/dotbridge"]
CMD ["serve"]
