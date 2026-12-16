import { useContext, useState } from "react";
import { api, type Branch, can } from "../api";
import { BranchView, BranchSection } from "../components/branchview";
import { CheckpointPanel } from "../components/checkpoints";
import { ConnectPanel } from "../components/connect";
import { ForkBranch } from "../components/forkbranch";
import { UpgradePanel } from "../components/upgrade";
import { TunnelPanel } from "../components/tunnelpanel";
import { BranchHistory } from "../components/branchhistory";
import { BranchTabs, type BranchTab } from "../components/branchtabs";
import { SqlRunner } from "../components/sqlrunner";
import { engineLabel } from "../lib/format";
import { hasHistoryModule } from "../lib/history";
import { engineHasFeature, useCapabilities } from "../lib/caps";
import { Empty, ErrorLine, Dialog } from "../components/ui";
import { GoContext } from "../lib/gocontext";
import { showCheckpoints } from "../lib/checkpoints";
import { useLive, useNow } from "../lib/live";
import { t } from "../lib/i18n";
import { ADMIN } from "../lib/nav";
import { EffectiveConfigTable } from "./BaseConfig";
import { DeleteBranch } from "./Branches";

function BranchConfigPanel({ name }: { name: string }) {
  const { data: view, error } = useLive(() => api.getBranchConfig(name), ["branch", "base", "setting"]);
  if (error) return <ErrorLine error={error} />;
  if (!view) return null;
  const warnings = view.warnings ?? [];
  return (
    <>
      {warnings.map((w, i) => (
        <p key={i} className="reason warn">
          {w}
        </p>
      ))}
      <EffectiveConfigTable entries={view.effective} />
    </>
  );
}

export function ResetBranch({ branch, onClose, onConfirm }: { branch: Branch; onClose: () => void; onConfirm: () => void }) {
  return (
    <Dialog title={t("Reset {name}?", { name: branch.name })} onClose={onClose}>
      <p className="muted">{t("Reset {name} to the data of its Snapshot? Changes you made are lost. Checkpoints are kept.", { name: branch.name })}</p>
      <div className="form-actions">
        <button type="button" onClick={onClose}>
          {t("Cancel")}
        </button>
        <button type="button" className="danger-button" onClick={onConfirm}>
          {t("Confirm reset")}
        </button>
      </div>
    </Dialog>
  );
}

export function createResetHandlers(
  branchName: string,
  setResetting: (open: boolean) => void,
  run: (p: Promise<unknown>) => Promise<unknown>,
  resetFn: (name: string) => Promise<unknown> = api.resetBranch,
) {
  return {
    onReset: () => setResetting(true),
    onClose: () => setResetting(false),
    onConfirm: () => {
      setResetting(false);
      return run(resetFn(branchName));
    },
  };
}

// BranchDetail is the page of one branch (/admin/branches/<name>).
export function BranchDetail({ name }: { name: string }) {
  const go = useContext(GoContext);
  const { data: branches, error, reload } = useLive(api.branches, ["branch", "operation"]);
  const { data: cluster } = useLive(api.cluster, ["node"]);
  const [deleting, setDeleting] = useState(false);
  const [resetting, setResetting] = useState(false);
  const [forking, setForking] = useState<{ checkpoint?: string } | null>(null);
  const [actionError, setActionError] = useState<unknown>(null);
  const caps = useCapabilities();
  useNow();
  const back = () => go(`${ADMIN}/branches`);
  const run = (p: Promise<unknown>) => p.then(() => setActionError(null), (e: unknown) => setActionError(e));
  const b = branches?.find((x) => x.name === name);
  if (!branches) return <section className="page"><ErrorLine error={error} /></section>;
  if (!b) {
    return (
      <section className="page">
        <Empty line={t("No such branch.")} action={<button onClick={back}>{t("Back to Branches")}</button>} />
      </section>
    );
  }
  const ready = b.status === "ready";
  const engine = engineLabel(b.runtime).engine;
  const cpFeature = engineHasFeature(caps, engine, "checkpoints");
  const queryFeature = engineHasFeature(caps, engine, "query");
  const upgradeFeature = engineHasFeature(caps, engine, "upgrade");
  const sections: BranchSection[] = [];
  if (ready && can("branch.connect")) sections.push({ id: "connect", title: t("Connect"), body: <ConnectPanel branch={b.name} proxy={b.proxy} /> });
  // SQL, Checkpoints and Transactions are tabs of one section, in that order.
  const tabs: BranchTab[] = [];
  if (ready && can("branch.query")) {
    tabs.push({
      id: "sql",
      label: "SQL",
      hint: "Run queries on this Branch.",
      body:
        queryFeature === false ? (
          <p className="muted small">
            {t("Not supported for this engine")}: {t("Interactive SQL queries are not supported for this engine.")}
          </p>
        ) : (
          <SqlRunner name={b.name} engine={engine} />
        ),
    });
  }
  if (["ready", "restoring"].includes(b.status)) {
    if (cpFeature === false && ["branch.checkpoint", "branch.restore", "branch.checkpoint.delete", "branch.checkpoint_delete"].some(can)) {
      tabs.push({
        id: "checkpoints",
        label: "Checkpoints",
        body: (
          <p className="muted small">
            {t("Not supported for this engine")}: {t("Checkpoints are not supported for this engine.")}
          </p>
        ),
      });
    } else if (showCheckpoints(b, can)) {
      tabs.push({
        id: "checkpoints",
        label: "Checkpoints",
        body: <CheckpointPanel branch={b} ready={ready} allow={can} hideTitle onFork={can("branch.fork") ? (cp) => setForking({ checkpoint: cp }) : undefined} />,
      });
    }
  }
  if (b.record && hasHistoryModule(caps) && can("ext.history.read")) tabs.push({ id: "transactions", label: "Transactions", hint: "Recorded changes of this Branch, newest first. You can search or filter them and, where your role allows, go back to a point in time.", body: <BranchHistory branch={b} ready={ready} allow={can} onForked={(made) => go(`${ADMIN}/branches/${encodeURIComponent(made)}`)} /> });
  if (ready && caps?.tunnel && (can("branch.tunnel") || can("tunnel.read"))) {
    tabs.push({
      id: "tunnel",
      label: "Tunnel",
      body: <TunnelPanel branch={b.name} canCreate={can("branch.tunnel")} canRead={can("tunnel.read")} canRevoke={can("tunnel.revoke")} />,
    });
  }
  if (tabs.length > 0) sections.push({ id: "tabs", title: "", body: <BranchTabs bare branch={b.name} tabs={tabs} /> });
  if (ready && can("branch.upgrade")) {
    sections.push({
      id: "upgrade",
      title: t("Upgrade"),
      body:
        upgradeFeature === false ? (
          <p className="muted small">
            {t("Not supported for this engine")}: {t("In-place upgrades are not supported for this engine.")}
          </p>
        ) : (
          <UpgradePanel branch={b} ready={ready} allow={can} onChange={() => undefined} />
        ),
    });
  }
  if (["mysql", "mariadb", "postgres"].includes(engine)) {
    sections.push({
      id: "config",
      title: "Configuration",
      body: <BranchConfigPanel name={b.name} />,
    });
  }
  const resetHandlers = createResetHandlers(b.name, setResetting, run);
  const max = Math.max(1, ...branches.map((x) => x.storage?.referenced ?? 0));
  return (
    <>
      <ErrorLine error={error ?? actionError} />
      <BranchView
        b={b}
        clustered={cluster?.mode === "cluster"}
        max={max}
        sections={sections}
        allow={can}
        onBack={back}
        onExtend={(ttl) => run(api.extendBranch(b.name, ttl))}
        onReset={resetHandlers.onReset}
        onPause={() => run(api.pauseBranch(b.name))}
        onResume={() => run(api.resumeBranch(b.name))}
        onRecreate={() => run(api.recreateBranch(b.name))}
        onDelete={() => setDeleting(true)}
        onFork={can("branch.fork") ? () => setForking({}) : undefined}
        onOpenParent={(parent) => go(`${ADMIN}/branches/${encodeURIComponent(parent)}`)}
        onChanged={reload}
        onCopyProxy={() => run(api.dsn(b.name, "proxy").then((d) => navigator.clipboard.writeText(d)))}
      />
      {resetting && (
        <ResetBranch
          branch={b}
          onClose={resetHandlers.onClose}
          onConfirm={resetHandlers.onConfirm}
        />
      )}
      {deleting && <DeleteBranch branch={b} onClose={() => setDeleting(false)} onDeleted={back} />}
      {forking && <ForkBranch branch={b} initialCheckpoint={forking.checkpoint} onClose={() => setForking(null)} onForked={(made) => go(`${ADMIN}/branches/${encodeURIComponent(made)}`)} />}
    </>
  );
}
