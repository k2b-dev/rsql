export interface ApiErrorBody {
  statement_index?: number;
  /** Stable server code; SQL resource limits use "sql_limit_exceeded" (HTTP 413). */
  error: string;
  message: string;
}

export type RsqlResult<T> =
  | { ok: true; data: T; status: number; headers: Headers }
  | { ok: false; error: ApiErrorBody; status: number; headers: Headers };

export interface CreateRsqlClientOptions {
  url: string;
  token: string;
  fetch?: typeof fetch;
}

export interface NamespaceConfig {
  /** Overwrite deleted FTS5 entries; default false. Enable before retention deletions. */
  fts_secure_delete?: boolean;
  journal_mode: string;
  synchronous?: "full" | "normal";
  busy_timeout: number;
  max_db_size?: number;
  query_timeout: number;
  /** Optional. Omit to apply the server default (true). Send false to
   *  explicitly disable foreign-key enforcement for the namespace. */
  foreign_keys?: boolean;
  read_only?: boolean;
}

export interface NamespaceDefinition {
  name: string;
  config?: NamespaceConfig;
}

export interface ColumnDefinition {
  name: string;
  type: string;
  not_null?: boolean;
  unique?: boolean;
  default?: unknown;
  index?: boolean;
  pattern?: string;
  max_length?: number;
  min?: number;
  max?: number;
  auto?: boolean;
  options?: string[];
  formula?: string;
  metadata?: Record<string, unknown>;
  primary_key?: boolean;
  read_only?: boolean;
}

export interface TableCreateRequest {
  type: "table" | "view";
  name: string;
  metadata?: Record<string, unknown>;
  columns?: ColumnDefinition[];
  sql?: string;
  /** Audit-meta passthrough. Wire key is `_meta` so it cannot collide with
   *  a user-defined column named `meta`. */
  _meta?: Record<string, unknown>;
}

export interface TableUpdateRequest {
  rename?: string;
  add_columns?: ColumnDefinition[];
  drop_columns?: string[];
  rename_columns?: Record<string, string>;
  sql?: string;
  metadata?: Record<string, unknown>;
  _meta?: Record<string, unknown>;
}

export interface IndexCreateRequest {
  type: "index" | "unique" | "fts";
  name?: string;
  columns: string[];
  _meta?: Record<string, unknown>;
}

export interface ListMeta {
  total_count?: number;
  filter_count?: number;
  limit: number;
  offset: number;
}

export interface ListResponse<T> {
  data: T[];
  meta: ListMeta;
}

export interface QueryStatement {
  sql: string;
  params?: unknown[];
}

/** Bound SQL; exec is the default, query returns rows (including RETURNING). */
export interface TransactionStatement extends QueryStatement {
  mode?: "exec" | "query";
}

export interface ExecResult {
  changes: number;
  lastInsertRowid?: number;
}

export type StatementResult<Row extends Record<string, unknown> = Record<string, unknown>> =
  | ExecResult
  | {
      data: Row[];
      /** The result's column names in statement order, also when no row matches. Always set by servers from 1.4.0 on. */
      columns?: string[];
    };

export interface TransactionResult<Row extends Record<string, unknown> = Record<string, unknown>> {
  results: StatementResult<Row>[];
}

export interface QueryRequest {
  sql?: string;
  params?: unknown[];
  statements?: QueryStatement[];
}

export interface ChangelogEntry {
  id: number;
  timestamp: string;
  action: string;
  table: string;
  detail: Record<string, unknown>;
  _meta?: Record<string, unknown>;
}

export interface SSEEvent {
  namespace?: string;
  table: string;
  action: string;
  source_table?: string;
  source_action?: string;
  row?: Record<string, unknown>;
  row_count?: number;
  row_ids?: Array<string | number>;
  detail?: Record<string, unknown>;
  _meta?: Record<string, unknown>;
  timestamp: string;
}

export interface SSESubscribeOptions {
  tables?: string[];
  signal?: AbortSignal;
}

export interface SSESubscription {
  stream: AsyncIterable<SSEEvent>;
  response: Response;
  close: () => void;
}

export type QueryInput = URLSearchParams | Record<string, QueryValue | QueryValue[]>;
export type QueryValue = string | number | boolean | null | undefined;

export interface MutateOptions {
  prefer?: string;
  meta?: Record<string, unknown>;
}

export interface ImportFile {
  filename: string;
  content: Blob | ArrayBuffer | Uint8Array | string;
  contentType?: string;
}

export interface NamespaceRecord {
  name: string;
  created_at?: string;
  db_path?: string;
  config?: NamespaceConfig;
  last_activity_at?: string;
  storage?: StorageSnapshot;
}

export interface NamespaceListOptions {
  limit?: number;
  cursor?: string;
}

export interface NamespacePage {
  data: NamespaceRecord[];
  next_cursor?: string;
}

export type OverviewWindowName = "1h" | "24h" | "7d" | "30d";

export interface StorageSnapshot {
  used_bytes: number;
  allocated_bytes: number;
  wal_bytes: number;
  disk_bytes: number;
}

export interface OverviewLatency {
  count: number;
  average_ms: number;
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
}

export interface NamespaceOverview {
  generated_at: string;
  window: {
    name: OverviewWindowName;
    from: string;
    to: string;
    resolution: "5m" | "1h";
  };
  health: {
    status: "healthy" | "degraded";
    mode: "read_write" | "read_only";
    issues: string[];
  };
  storage: StorageSnapshot & {
    reclaimable_bytes: number;
    quota_bytes: number;
    remaining_bytes: number | null;
    usage_ratio: number | null;
    database_file_bytes: number;
    shm_bytes: number;
  };
  activity: {
    requests: number;
    reads: number;
    writes: number;
    errors: number;
    error_rate: number;
    response_bytes: number;
    last_activity_at: string | null;
    series: Array<{
      timestamp: string;
      reads: number;
      writes: number;
      errors: number;
    }>;
  };
  read_latency: OverviewLatency;
  write_latency: OverviewLatency;
  write_contention: {
    wait: OverviewLatency;
    busy_errors: number;
    timeouts: number;
    quota_rejections: number;
  };
  schema: {
    tables: number;
    views: number;
    indexes: number;
    fts_indexes: number;
  };
  realtime: {
    subscribers: number;
  };
  top_operations: Array<{
    name: string;
    count: number;
    errors: number;
    error_rate: number;
    latency: OverviewLatency;
  }>;
  growth?: {
    bytes_per_day: number;
    sample_count: number;
    projected_full_at: string | null;
  };
}

export interface NamespacesModule {
  create(request: NamespaceDefinition): Promise<RsqlResult<NamespaceRecord>>;
  list(options?: NamespaceListOptions): Promise<RsqlResult<NamespacePage>>;
  listAll(): Promise<RsqlResult<NamespaceRecord[]>>;
  get(name: string): Promise<RsqlResult<NamespaceRecord>>;
  update(name: string, config: NamespaceConfig): Promise<RsqlResult<NamespaceRecord>>;
  delete(name: string): Promise<RsqlResult<void>>;
  /** Requests addressing the target during the copy return 409 (conflict). */
  duplicate(source: string, target: string): Promise<RsqlResult<{ source: string; target: string }>>;
  /** Stream a consistent SQLite snapshot. The caller consumes response.body. */
  exportDb(name: string): Promise<RsqlResult<Response>>;
  importDb(name: string, file: ImportFile): Promise<RsqlResult<{ imported: boolean; type: string }>>;
  importCsv(name: string, table: string, file: ImportFile): Promise<RsqlResult<{ inserted: number }>>;
}

export interface TablesModule {
  list(): Promise<RsqlResult<Array<Record<string, unknown>>>>;
  create(request: TableCreateRequest): Promise<RsqlResult<{ created: string; type: string }>>;
  get(name: string): Promise<RsqlResult<Record<string, unknown>>>;
  update(name: string, request: TableUpdateRequest): Promise<RsqlResult<{ updated: boolean }>>;
  delete(name: string, meta?: Record<string, unknown>): Promise<RsqlResult<void>>;
}

export interface RowsModule<Row extends Record<string, unknown>> {
  list(query?: QueryInput): Promise<RsqlResult<ListResponse<Row> | { data: Row[] }>>;
  insert(
    rows: Partial<Row> | Array<Partial<Row>>,
    options?: MutateOptions,
  ): Promise<RsqlResult<{ data: Row[] } | { inserted: number }>>;
  get(id: number): Promise<RsqlResult<Row>>;
  update(id: number, payload: Record<string, unknown>, options?: MutateOptions): Promise<RsqlResult<{ data: Row[] } | { updated: number }>>;
  delete(id: number, options?: MutateOptions): Promise<RsqlResult<{ data: Row[] } | { deleted: number } | void>>;
  bulkUpdate(
    query: QueryInput,
    payload: Record<string, unknown>,
    options?: MutateOptions,
  ): Promise<RsqlResult<{ data: Row[] } | { updated: number }>>;
  bulkDelete(query: QueryInput, options?: MutateOptions): Promise<RsqlResult<{ data: Row[] } | { deleted: number } | void>>;
}

export interface TableExportOptions {
  format: "csv";
  /** Filter / select / order / search params, identical to rows.list. */
  query?: QueryInput;
  /** Prepend the UTF-8 BOM (0xEF 0xBB 0xBF) for Excel compatibility. */
  bom?: boolean;
}

export interface TableModule<Row extends Record<string, unknown>> {
  rows: RowsModule<Row>;
  indexes: {
    create(request: IndexCreateRequest): Promise<RsqlResult<{ created: boolean }>>;
    delete(indexName: string, meta?: Record<string, unknown>): Promise<RsqlResult<void>>;
  };
  schema: {
    get(): Promise<RsqlResult<Record<string, unknown>>>;
    update(request: TableUpdateRequest): Promise<RsqlResult<{ updated: boolean }>>;
    delete(meta?: Record<string, unknown>): Promise<RsqlResult<void>>;
  };
  /**
   * Stream the table contents in the requested format. Returns the underlying
   * Response so callers can decide how to consume the body (text(), blob(),
   * getReader(), pipe to disk).
   */
  export(options: TableExportOptions): Promise<RsqlResult<Response>>;
}

export interface NamespaceModule {
  readonly name: string;
  /** Finalize committed deletions; retry database_busy or sql_timeout. FTS may return 409 fts_purge_disabled or fts_residue. */
  purge(): Promise<RsqlResult<void>>;
  tables: TablesModule;
  table<Row extends Record<string, unknown> = Record<string, unknown>>(name: string): TableModule<Row>;
  query: {
    /** One statement answers `{ data, columns }`, a batch `{ results: [{ data, columns }] }`; `columns` keeps statement order (servers from 1.4.0 on). */
    run(request: QueryRequest): Promise<RsqlResult<Record<string, unknown>>>;
    batch(statements: QueryStatement[]): Promise<RsqlResult<Record<string, unknown>>>;
    exec(statement: QueryStatement): Promise<RsqlResult<ExecResult>>;
    transaction<Row extends Record<string, unknown> = Record<string, unknown>>(
      statements: TransactionStatement[],
      options?: { meta?: Record<string, unknown> },
    ): Promise<RsqlResult<TransactionResult<Row>>>;
  };
  changelog: {
    list(options?: { table?: string; limit?: number; offset?: number }): Promise<RsqlResult<ChangelogEntry[]>>;
  };
  overview: {
    get(options?: { window?: OverviewWindowName }): Promise<RsqlResult<NamespaceOverview>>;
  };
  events: {
    subscribe(options?: SSESubscribeOptions): Promise<RsqlResult<SSESubscription>>;
  };
}

export interface RsqlClient {
  namespaces: NamespacesModule;
  ns(name: string): NamespaceModule;
}
