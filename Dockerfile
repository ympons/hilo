FROM gcr.io/distroless/static-debian12:nonroot
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/hilo /usr/local/bin/hilo
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/hilo"]
