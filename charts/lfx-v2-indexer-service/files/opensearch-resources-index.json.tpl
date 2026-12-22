{
  "settings": {
    "index": {
      "number_of_shards": {{ .Values.opensearch.indexingJob.numberOfShards }},
      "number_of_replicas": {{ .Values.opensearch.indexingJob.numberOfReplicas }},
      "refresh_interval": "1s",
      "analysis": {
        "filter": {
          "strip_combining_accents": {
            "type": "pattern_replace",
            "pattern": "[\\u0300-\\u036f]",
            "replacement": ""
          }
        },
        "analyzer": {
          "name_folding": {
            "type": "custom",
            "tokenizer": "standard",
            "filter": ["lowercase", "strip_combining_accents", "asciifolding"]
          }
        }
      }
    }
  },
  "mappings": {
    "properties": {
      "object_ref": { "type": "keyword" },
      "object_type": { "type": "keyword" },
      "object_id": { "type": "keyword" },
      "parent_refs": { "type": "keyword" },
      "sort_name": { "type": "keyword" },
      "name_and_aliases": {
        "type": "search_as_you_type",
        "fields": {
          "folded": { "type": "search_as_you_type", "analyzer": "name_folding" }
        }
      },
      "tags": { "type": "keyword" },
      "public": { "type": "boolean" },
      "access_check_query": {
        "type": "text",
        "fields": {
          "keyword": { "type": "keyword", "ignore_above": 256 }
        }
      },
      "access_check_object": { "type": "keyword" },
      "access_check_relation": { "type": "keyword" },
      "history_check_query": {
        "type": "text",
        "fields": {
          "keyword": { "type": "keyword", "ignore_above": 256 }
        }
      },
      "history_check_object": { "type": "keyword" },
      "history_check_relation": { "type": "keyword" },
      "latest": { "type": "boolean" },
      "audit_source_revision": { "type": "long", "index": false },
      "audit_event_key": { "type": "keyword", "index": false },
      "audit_event_fingerprint": { "type": "keyword", "index": false },
      "audit_mutation_key": { "type": "keyword", "index": false },
      "audit_mutation_fingerprint": { "type": "keyword", "index": false },
      "audit_projection_order_time": { "type": "keyword", "index": false },
      "audit_projection_order_key": { "type": "keyword", "index": false },
      "created_at": { "type": "date" },
      "updated_at": { "type": "date" },
      "deleted_at": { "type": "date" },
      "data": {
        "type": "flat_object"
      },
      "fulltext": {
        "type": "match_only_text"
      },
      "contacts": {
        "type": "nested",
        "properties": {
          "lfx_principal": { "type": "search_as_you_type" },
          "name": { "type": "search_as_you_type" },
          "emails": { "type": "search_as_you_type" },
          "bot": { "type": "boolean" },
          "profile": { "type": "flat_object" }
        }
      }
    }
  }
}
