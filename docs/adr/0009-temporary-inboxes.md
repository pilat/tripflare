# ADR-0009: Independent temporary inboxes

- **Status:** accepted
- **Date:** 2026-12-23

## Context

Users need to receive short-lived mail without operating another service. A message may contain private correspondence. Delivery also has a stronger durability requirement than the periodically flushed event buffer.

## Decision

Enable the inbox UI, API, apex MX and SMTP receiver together when an operator configures a listener. Generate a random 128-bit address for each inbox. Keep mail separate from tracker IDs, event streams and GeoIP data. Use the existing authenticated username for ownership.

Acknowledge delivery after SQLite commits. Check expiry and quota inside the insert so a deleted or expired inbox cannot receive mail during a long transaction. Return only bounded text and display it as text. Do not retain raw MIME or attachments.

## Consequences

SQLite handles synchronous writes and queues overlapping operations on one connection. An unavailable store delays or rejects deliveries. Quotas bound active storage. Expiration prevents new reads immediately, but cleanup runs periodically and backups can retain copies. Operators need a dedicated domain and inbound TCP port 25.

## Alternatives considered

A shared event buffer would expose messages to unrelated subscribers and could lose accepted deliveries on restart. A separate mail transfer agent would add a queue and operational dependencies beyond the single-binary deployment.
