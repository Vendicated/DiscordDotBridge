FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.26 AS build
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY src/ ./src/
ARG TARGETARCH
RUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -trimpath -o /discorddotbridge && mkdir /data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /discorddotbridge /usr/local/bin/discorddotbridge
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
WORKDIR /data
ENV DISCORDDOTBRIDGE_LISTEN=:8787
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/discorddotbridge"]
CMD ["serve"]
