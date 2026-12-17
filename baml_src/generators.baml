generator GoClient {
    output_type "go"
    output_dir "../baml_client"
    version "0.219.0"
    default_client_mode "sync"
    client_package_name "stawi.org/overdo/baml_client"
    on_generate "gofmt -w . && goimports -w . && go mod tidy"
}
