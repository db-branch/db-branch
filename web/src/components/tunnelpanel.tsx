import { useEffect, useRef, useState } from "react";
import { api, TunnelInfo } from "../api";
import { shellQuote } from "../lib/clientfiles";
import { bytes, relative } from "../lib/format";
import { t } from "../lib/i18n";
import { CopyButton } from "./marks";
import { ErrorLine } from "./ui";

export function TunnelPanel({
  branch,
  canCreate = false,
  canRead,
  canRevoke,
}: {
  branch: string;
  canCreate?: boolean;
  canRead: boolean;
  canRevoke: boolean;
}) {
  const [tunnels, setTunnels] = useState<TunnelInfo[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [revoking, setRevoking] = useState<string | null>(null);
  const branchRef = useRef(branch);
  branchRef.current = branch;

  useEffect(() => {
    setTunnels(null);
    setError(null);
    if (!canRead) return;
    let cancelled = false;
    const poll = () => {
      api.tunnels(branch).then(
        (list) => {
          if (cancelled) return;
          setTunnels(list);
          setError(null);
        },
        (e: unknown) => {
          if (!cancelled) setError(e);
        },
      );
    };
    poll();
    const id = setInterval(poll, 10_000);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [branch, canRead]);

  const cmd = `db-branch tunnel ${shellQuote(branch)}`;
  const disconnect = (id: string) => {
    const reqBranch = branch;
    setRevoking(id);
    api.revokeTunnel(id).then(
      () => {
        if (branchRef.current !== reqBranch) return;
        setRevoking(null);
        if (!canRead) return;
        api.tunnels(reqBranch).then(
          (list) => {
            if (branchRef.current !== reqBranch) return;
            setTunnels(list);
            setError(null);
          },
          (e: unknown) => {
            if (branchRef.current !== reqBranch) return;
            setError(e);
          },
        );
      },
      (e: unknown) => {
        if (branchRef.current !== reqBranch) return;
        setRevoking(null);
        setError(e);
      },
    );
  };

  return (
    <div className="tunnel-panel">
      <p className="muted small">{t("Opens an encrypted HTTPS WebSocket tunnel to a local 127.0.0.1 port using short-lived JIT database credentials.")}</p>
      {canCreate && (
        <div className="connect-snippet">
          <pre className="mono">{cmd}</pre>
          <CopyButton showState label={t("Copy")} load={() => Promise.resolve(cmd)} />
        </div>
      )}
      {canRead && (
        <>
          <ErrorLine error={error} />
          {tunnels && tunnels.length === 0 && <p className="muted small">{t("No active tunnels for this branch.")}</p>}
          {tunnels && tunnels.length > 0 && (
            <table className="table">
              <thead>
                <tr>
                  <th>{t("State")}</th>
                  <th>{t("JIT user")}</th>
                  <th>{t("Client IP")}</th>
                  <th>{t("Traffic")}</th>
                  <th>{t("Expires")}</th>
                  {canRevoke && <th />}
                </tr>
              </thead>
              <tbody>
                {tunnels.map((item) => (
                  <tr key={item.id}>
                    <td>
                      <span className={`badge ${item.state === "connected" ? "ok" : ""}`}>{t(item.state)}</span>
                    </td>
                    <td className="mono">{item.jit_user || "—"}</td>
                    <td className="mono muted">{item.client_ip || "—"}</td>
                    <td className="mono muted">{`${bytes(item.bytes_tx)} / ${bytes(item.bytes_rx)}`}</td>
                    <td className="muted">{relative(item.expires_at)}</td>
                    {canRevoke && (
                      <td>
                        <button type="button" className="danger-button small" disabled={revoking === item.id} onClick={() => disconnect(item.id)}>
                          {t("Disconnect")}
                        </button>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
    </div>
  );
}
