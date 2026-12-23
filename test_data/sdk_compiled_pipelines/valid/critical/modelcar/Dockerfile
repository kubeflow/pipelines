FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

# The OCI importer in modelcar.py checks the file layout. Generate it locally
# so cold CI builds can run without contacting a model hub. The empty
# safetensors file has an eight-byte length followed by a padded JSON header.
RUN mkdir /models && cd /models && \
    for file in added_tokens.json config.json generation_config.json normalizer.json \
        preprocessor_config.json special_tokens_map.json tokenizer.json \
        tokenizer_config.json vocab.json; do \
        printf '{}\n' > "$file" || exit 1; \
    done && \
    printf '#version: 0.2\n' > merges.txt && \
    printf '\010\000\000\000\000\000\000\000{}      ' > model.safetensors
