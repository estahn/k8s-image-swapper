# Images are copied in-process by the native image backend. skopeo stays in
# the image as its fallback, installed from the pinned Alpine release.
FROM alpine:3.25.1
RUN ["apk", "add", "--no-cache", "skopeo"]

COPY k8s-image-swapper /

ENTRYPOINT ["/k8s-image-swapper"]

ARG BUILD_DATE
ARG VCS_REF

LABEL maintainer="k8s-image-swapper <https://github.com/estahn/k8s-image-swapper/issues>" \
      org.opencontainers.image.title="k8s-image-swapper" \
      org.opencontainers.image.description="Mirror images into your own registry and swap image references automatically." \
      org.opencontainers.image.url="https://github.com/estahn/k8s-image-swapper" \
      org.opencontainers.image.source="https://github.com/estahn/k8s-image-swapper" \
      org.opencontainers.image.vendor="estahn" \
      org.label-schema.schema-version="1.0" \
      org.label-schema.name="k8s-image-swapper" \
      org.label-schema.description="Mirror images into your own registry and swap image references automatically." \
      org.label-schema.url="https://github.com/estahn/k8s-image-swapper" \
      org.label-schema.vcs-url="git@github.com:estahn/k8s-image-swapper.git" \
      org.label-schema.vendor="estahn" \
      org.opencontainers.image.revision="$VCS_REF" \
      org.opencontainers.image.created="$BUILD_DATE" \
      org.label-schema.vcs-ref="$VCS_REF" \
      org.label-schema.build-date="$BUILD_DATE"
