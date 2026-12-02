FROM scratch
ARG TARGETOS
ARG TARGETARCH
COPY --chmod=0555 dist/${TARGETOS}-${TARGETARCH}/oom-probe /oom-probe
USER 65532:65532
ENTRYPOINT ["/oom-probe"]
CMD ["serve"]
