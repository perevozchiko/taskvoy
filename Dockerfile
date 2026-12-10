FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Сколько ядер занимать сборкой: --build-arg JOBS=2
ARG JOBS
RUN mkdir /data && GOMAXPROCS=$JOBS CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /taskvoy .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /taskvoy /usr/local/bin/taskvoy
COPY --from=build --chown=nonroot:nonroot /data /data
ENV TASKVOY_DB=/data/taskvoy.db TASKVOY_ADDR=:8700
VOLUME /data
EXPOSE 8700
ENTRYPOINT ["taskvoy"]
