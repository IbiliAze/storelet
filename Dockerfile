# The release image. It only copies: goreleaser, or `make image`, has already
# built the program into <os>/<arch>/storelet beside this file.
#
# The base has no shell and no package manager, holds the CA certificates that
# the providers need, and runs as user 65532.
FROM gcr.io/distroless/static-debian13:nonroot
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/storelet /usr/bin/storelet
# Mount the config here. Secrets come from the environment, or from files that
# the config names.
ENV STORELET_CONFIG=/etc/storelet/storelet.yaml
EXPOSE 8080
ENTRYPOINT ["/usr/bin/storelet"]
CMD ["serve"]
