export function PageLoadError() {
  return (
    <main role="alert" style={{ padding: 24 }}>
      <p>页面加载失败。</p>
      <button className="secondary" type="button" onClick={() => window.location.reload()}>重新加载</button>
    </main>
  );
}
