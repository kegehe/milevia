import { useEffect, useState } from "react";

type SQLiteObject = { name: string; type: "table" | "view" };
type SQLiteColumn = { name: string; type: string; notNull: boolean; default: string; primaryKey: boolean };
type SQLiteCell = { kind: string; value?: string | number | boolean; length?: number; truncated?: boolean };
type SQLiteRows = { columns: string[]; rows: SQLiteCell[][]; offset: number; limit: number; hasMore: boolean };

interface SqliteViewerProps {
  projectId: string;
  conversationId?: string;
  path: string;
  request: <T>(path: string, init?: RequestInit) => Promise<T>;
  onNotDatabase: () => void;
}

type RequestError = Error & { code?: string };
type SQLiteDatabaseState =
  | { status: "loading" }
  | { status: "error"; message: string }
  | { status: "ready"; objects: SQLiteObject[] };

type SQLiteDatabasePreviewProps = Pick<SqliteViewerProps, "request" | "onNotDatabase"> & {
  base: string;
  query: string;
};

const pageSize = 100;

export function SqliteViewer({ projectId, conversationId, path, request, onNotDatabase }: SqliteViewerProps) {
  const base = `/api/projects/${projectId}/fs/sqlite`;
  const query = `path=${encodeURIComponent(path)}${conversationId ? `&conversationId=${encodeURIComponent(conversationId)}` : ""}`;
  return <SqliteDatabasePreview key={`${base}?${query}`} base={base} query={query} request={request} onNotDatabase={onNotDatabase} />;
}

function SqliteDatabasePreview({ base, query, request, onNotDatabase }: SQLiteDatabasePreviewProps) {
  const [database, setDatabase] = useState<SQLiteDatabaseState>({ status: "loading" });
  const [selected, setSelected] = useState<string>("");

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setDatabase({ status: "loading" });
    void request<{ tables: SQLiteObject[] }>(`${base}/tables?${query}`, { signal })
      .then((response) => {
        if (signal.aborted) return;
        const objects = response.tables ?? [];
        setSelected(objects[0]?.name ?? "");
        setDatabase({ status: "ready", objects });
      })
      .catch((reason: unknown) => {
        if (signal.aborted) return;
        if ((reason as RequestError | null)?.code === "sqlite_not_database") {
          onNotDatabase();
          return;
        }
        setDatabase({ status: "error", message: reason instanceof Error ? reason.message : "无法读取数据库" });
      });
    return () => controller.abort();
  }, [base, query, request, onNotDatabase]);

  if (database.status === "loading") return <div className="file-editor-loading"><div className="file-editor-spinner" /><span>加载数据库...</span></div>;
  if (database.status === "error") return <div className="file-preview-message error">数据库预览失败：{database.message}</div>;
  if (database.objects.length === 0) return <div className="file-preview-message">数据库中没有可显示的表或视图。</div>;

  return (
    <div className="sqlite-viewer">
      <aside className="sqlite-objects" aria-label="数据库对象">
        {database.objects.map((object) => <button type="button" key={`${object.type}:${object.name}`} className={object.name === selected ? "active" : ""} onClick={() => setSelected(object.name)}><span>{object.type === "view" ? "视图" : "表"}</span>{object.name}</button>)}
      </aside>
      {selected && <SqliteObjectPreview key={selected} base={base} query={`${query}&table=${encodeURIComponent(selected)}`} request={request} />}
    </div>
  );
}

function SqliteObjectPreview({ base, query, request }: Omit<SQLiteDatabasePreviewProps, "onNotDatabase">) {
  const [columns, setColumns] = useState<SQLiteColumn[]>([]);
  const [rows, setRows] = useState<SQLiteRows | null>(null);
  const [pageRequest, setPageRequest] = useState({ offset: 0, loadSchema: true });
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const { offset, loadSchema } = pageRequest;
    void Promise.all([
      loadSchema ? request<{ columns: SQLiteColumn[] }>(`${base}/schema?${query}`, { signal }) : null,
      request<SQLiteRows>(`${base}/rows?${query}&limit=${pageSize}&offset=${offset}`, { signal }),
    ]).then(([schema, page]) => {
      if (signal.aborted) return;
      if (schema) setColumns(schema.columns ?? []);
      setRows(page);
      setLoading(false);
    }).catch((reason: unknown) => {
      if (signal.aborted) return;
      controller.abort();
      setError(reason instanceof Error ? reason.message : "无法读取数据表");
      setLoading(false);
    });
    return () => controller.abort();
  }, [base, query, request, pageRequest]);

  const loadPage = (offset: number, loadSchema = false) => {
    setLoading(true);
    setError(null);
    setPageRequest({ offset, loadSchema });
  };

  const requestedPage = Math.floor(pageRequest.offset / pageSize) + 1;

  return (
    <section className="sqlite-data">
      {error !== null && <div className="sqlite-preview-error">
        <span role="alert">{pageRequest.loadSchema ? "读取数据库对象失败" : `第 ${requestedPage} 页加载失败`}：{error}</span>
        <button type="button" className="file-editor-cancel" onClick={() => loadPage(pageRequest.offset, pageRequest.loadSchema)}>{pageRequest.loadSchema ? "重试" : `重试第 ${requestedPage} 页`}</button>
      </div>}
      {loading && !rows && <div className="file-editor-loading" role="status"><div className="file-editor-spinner" /><span>加载数据...</span></div>}
      {columns.length > 0 && <div className="sqlite-columns">{columns.map((column) => <span key={column.name} title={column.type || "未声明类型"}>{column.name}{column.primaryKey ? " PK" : ""}</span>)}</div>}
      {rows && <div className="sqlite-table-wrap"><table><thead><tr>{rows.columns.map((column) => <th key={column}>{column}</th>)}</tr></thead><tbody>{rows.rows.map((row, rowIndex) => <tr key={rowIndex}>{row.map((cell, index) => <td key={index} title={cell.truncated ? `内容已截断，原始长度 ${cell.length}` : undefined}>{formatCell(cell)}</td>)}</tr>)}</tbody></table></div>}
      {rows && <div className="sqlite-pagination"><button type="button" onClick={() => loadPage(rows.offset - rows.limit)} disabled={loading || rows.offset === 0}>上一页</button><span>第 {Math.floor(rows.offset / rows.limit) + 1} 页</span><button type="button" onClick={() => loadPage(rows.offset + rows.limit)} disabled={loading || !rows.hasMore}>下一页</button></div>}
    </section>
  );
}

function formatCell(cell: SQLiteCell): string {
  if (cell.kind === "null") return "NULL";
  if (cell.kind === "blob") return `BLOB (${cell.length ?? 0} bytes)`;
  return String(cell.value ?? "");
}
