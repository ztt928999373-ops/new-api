FROM golang:1.26.11-alpine@sha256:ae52b5bc6ed045a9ed26ab03dc19327a802a9cc9aa8b27ed57f5c6b60579b0bb AS build
WORKDIR /src
COPY . .
RUN GOWORK=off go test -c -o /credential-tests ./service/credentials

FROM golang:1.26.11-alpine@sha256:ae52b5bc6ed045a9ed26ab03dc19327a802a9cc9aa8b27ed57f5c6b60579b0bb
COPY --from=build /credential-tests /credential-tests
ENTRYPOINT ["/credential-tests"]
