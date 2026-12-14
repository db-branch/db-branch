import { useContext, useEffect, useState } from "react";
import { api, can, isAdmin, TunnelInfo } from "../api";
import { useCapabilities } from "../lib/caps";
import { bytes, relative } from "../lib/format";
import { GoContext } from "../lib/gocontext";
import { t } from "../lib/i18n";
import { ADMIN } from "../lib/nav";
import { Empty, ErrorLine } from "../components/ui";

export function Tunnels() {
  const go = useContext(GoContext);
  const caps = useCapabilities();
  const [items, setItems] = useState<TunnelInfo[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [filter, setFilter] = useState("");
  const [revoking, setRevoking] = useState<string | null>(null);
  const canRevoke = isAdmin() || can("tunnel.revoke");

  const load = () => {
    api.tunnels().then(
      (list) => {
        setItems(list);
        setError(null);
      },
      (e: unknown) => setError(e),
    );
  };

  useEffect(() => {
    if (!caps || !caps.tunnel) return;
    load();
    const id = setInterval(load, 10_000);
    return () => clearInterval(id);
  }, [caps?.tunnel]);

  const revoke = (id: string) => {
    setRevoking(id);
    api.revokeTunnel(id).then(
      () => {
        setRevoking(null);
        load();
      },
      (e: unknown) => {
        setRevoking(null);
        setError(e);
      },
    );
  };

  const q = filter.trim().toLowerCase();
  const visible = (items ?? []).filter(
    (x) =>
      !q ||
      x.branch.toLowerCase().includes(q) ||
      x.owner_id.toLowerCase().includes(q) ||
      (x.jit_user ?? "").toLowerCase().includes(q) ||
      (x.client_ip ?? "").toLowerCase().includes(q) ||
      x.node.toLowerCase().includes(q),
  );

  const admin = isAdmin();
  const subtitle = admin
    ? t("Active and pending HTTPS WebSocket tunnels across every node in the cluster.")
    : t("Your active and pending HTTPS WebSocket tunnels across every node in the cluster.");

  return (
    <section className="page">
      <header className="page-head">
        <div>
          <h1>{t("Tunnels")}</h1>
          <p className="muted">{subtitle}</p>
        </div>
        <button type="button" onClick={load} disabled={!caps || !caps.tunnel}>
          {t("Refresh")}
        </button>
      </header>
      <ErrorLine error={error} />
      {caps && caps.tunnel === false ? (
        <Empty line={t("The tunnel module is not enabled or licensed on this cluster.")} />
      ) : (
        <>
          <div className="filterbar">
            <input type="search" placeholder={t("Filter by branch, user, JIT user, IP, node…")} value={filter} onChange={(e) => setFilter(e.target.value)} />
          </div>
          {items && visible.length === 0 && <Empty line={t("No active tunnels.")} />}
          {visible.length > 0 && (
            <table className="table">
              <thead>
                <tr>
                  <th>{t("Branch")}</th>
                  <th>{t("State")}</th>
                  <th>{t("Owner")}</th>
                  <th>{t("JIT user")}</th>
                  <th>{t("Client IP")}</th>
                  <th>{t("Node")}</th>
                  <th>{t("Traffic")}</th>
                  <th>{t("Expires")}</th>
                  {canRevoke && <th />}
                </tr>
              </thead>
              <tbody>
                {visible.map((item) => (
                  <tr key={item.id}>
                    <td>
                      <button
                        type="button"
                        className="link"
                        onClick={() => go(admin ? `${ADMIN}/branches/${encodeURIComponent(item.branch)}` : `/branch/${encodeURIComponent(item.branch)}`)}
                      >
                        {item.branch}
                      </button>
                    </td>
                    <td>
                      <span className={`badge ${item.state === "connected" ? "ok" : ""}`}>{t(item.state)}</span>
                    </td>
                    <td className="mono">{item.owner_id}</td>
                    <td className="mono">{item.jit_user || "—"}</td>
                    <td className="mono muted">{item.client_ip || "—"}</td>
                    <td className="mono muted">{item.node}</td>
                    <td className="mono muted">{`${bytes(item.bytes_tx)} / ${bytes(item.bytes_rx)}`}</td>
                    <td className="muted">{relative(item.expires_at)}</td>
                    {canRevoke && (
                      <td>
                        <button type="button" className="danger-button small" disabled={revoking === item.id} onClick={() => revoke(item.id)}>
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
    </section>
  );
}
