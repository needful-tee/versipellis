# Versipellis Roadmap

This is the high-level plan for features that are expected to be released within the next 12 months.

## 0-3 Months

1. Implement configurable HTTP pagination

2. Respect rate-limiting responses from HTTP servers (425, 429, 503)

3. Support session cookies (RFC 6265) in OAuth-based HTTP authentication and authorization

4. Trigger a token refresh on HTTP 401 responses to OAuth-based collector/sender requests

5. Share identical OAuth configurations across clients, with single-flight initialization

## 3-6 Months

1. Support dynamic evaluation of configuration expressions (e.g., secrets management & data checkpointing)

2. Support multi-step data collection (using one collector's results to populate another collector's query)

3. Support additional HTTP content encoding options (see issues #39, #40, #41)

   - Automatic decoding of incoming client requests and server responses
   - Configurable encoding of outgoing collector/sender requests

4. Support TLS configurations in `auth` sections

5. Support additional auth options, e.g., AWS, Azure, GCP, CyberArk, Workload Identity Federation (WIF)

## 6-12 Months

1. Support additional types of input sources and output destinations

   - OTLP and other observability data
   - More NoSQL data stores
   - WebSocket (RFC 6455)
   - Messaging queues
   - Cloud service providers

2. Support Apache Arrow as an in-memory format, and Apache Arrow Flight over gRPC

3. Support additional content types in HTTP senders

   - Tier 1: Apache Parquet, Protocol Buffers, Apache Avro
   - Tier 2: Apache ORC, MessagePack, CBOR (RFC 8949)

4. Support configurable fallback senders after delivery failures

   - Make the fallback sender configurable per sender, instead of just the DLQ
   - Attention: abort on startup if cycles are detected in any sender fallback chain
   - Add DLQ metadata for UX and automated recovery: the reason (e.g., parsing, shutdown, encoding, delivery), the source and intended destination, the format/content type, and whether the saved data is lossy

5. Support configurable tuning of connection pools

6. Ensure fairness between sources per sender

7. Signal backpressure from saturated senders
