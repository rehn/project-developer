"use client";
import { useEffect, useState } from "react";
import { api, type Project } from "@/lib/api";

type Entry = { path: string; size: number };
const size = (n: number) => (n >= 1 << 20 ? (n / (1 << 20)).toFixed(1) + " MB" : n >= 1 << 10 ? Math.round(n / 1024) + " kB" : n + " B");

/** Download files from `.uploaded/` in the project (the folder UploadButtons writes to). */
export default function DownloadButton({ project }: { project: Project }) {
  const [open, setOpen] = useState(false);
  const [files, setFiles] = useState<Entry[] | null>(null);
  const [err, setErr] = useState("");
  useEffect(() => { setOpen(false); setFiles(null); }, [project.id]);

  async function toggle() {
    if (open) return setOpen(false);
    setOpen(true); setErr(""); setFiles(null);
    try { setFiles(await api<Entry[]>(`/projects/${project.id}/uploaded`)); }
    catch (e: any) { setErr(e.message); }
  }

  return (
    <span style={{ position: "relative" }}>
      <button onClick={toggle} title="Download files from .uploaded/ in the project">Download…</button>
      {open && (
        <div className="card" style={{ position: "absolute", right: 0, top: "100%", zIndex: 10, minWidth: 260, maxHeight: 320, overflow: "auto", margin: "4px 0 0", padding: 8 }}>
          {err && <div className="error small">{err}</div>}
          {!err && files === null && <div className="muted small">Loading…</div>}
          {files?.length === 0 && <div className="muted small">Nothing in .uploaded/ yet</div>}
          {files?.map((f) => (
            <div key={f.path} className="row between small" style={{ flexWrap: "nowrap", padding: "2px 0" }}>
              <a href={`/api/projects/${project.id}/uploaded/file?path=${encodeURIComponent(f.path)}`} download style={{ wordBreak: "break-all" }}>{f.path}</a>
              <span className="muted" style={{ flexShrink: 0 }}>{size(f.size)}</span>
            </div>
          ))}
        </div>
      )}
    </span>
  );
}
