#!/usr/bin/env python3
"""Actual MCP calls in a disposable library; not a model-quality claim."""
import argparse
from contextlib import closing
import json
import sqlite3
from pathlib import Path
import subprocess
import tempfile
import time
from smoke import Host, rejects_cue_text


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary")
    opt = parser.parse_args()
    binary = str(Path(opt.binary).resolve())
    with tempfile.TemporaryDirectory(prefix="host-recall-isolated-") as temp:
        root = Path(temp)
        project = root / "business"
        project.mkdir()
        source = project / "agreement.txt"
        source.write_text("Synthetic owner-confirmed agreement, only for protocol tests.", encoding="utf-8")
        data = root / "library"
        config = root / "config.json"
        config.write_text("{}", encoding="utf-8")
        scope = "project:host-recall-fixture"
        setup = [binary, "setup", "--host", "zcode", "--config", str(config),
                 "--data-dir", str(data), "--project", str(project), "--scope", scope]
        subprocess.run(setup, check=True, capture_output=True)
        host = Host(binary, str(data))
        try:
            tools = {t["name"]: t for t in host.request("tools/list", {})["tools"]}
            for name in ("memory_experience_record", "memory_reference_record"):
                assert "use trigger_preview to tell the user" in tools[name]["description"], tools[name]
            assert "admission" in tools["memory_experience_record"]["inputSchema"]["required"]
            assert "admission" not in tools["memory_reference_record"]["inputSchema"]["properties"]

            def snapshot():
                with closing(sqlite3.connect((data / "memory.db").as_uri() + "?mode=ro", uri=True)) as database:
                    return tuple(database.iterdump())

            def admit(*ids):
                """Stand in for a review that admitted these records; this file is about the protocol."""
                with closing(sqlite3.connect(data / "memory.db", timeout=30)) as database:
                    database.execute("UPDATE entries SET recall_state=3 WHERE id IN (%s)" % ",".join("?" * len(ids)), ids)
                    database.commit()

            def assert_rejected_unchanged(payload, issue):
                before = snapshot()
                response = host.tool("memory_experience_record", payload, expect_error=True)
                message = response["content"][0]["text"]
                assert issue in message, response
                assert snapshot() == before, "rejected request changed the library"
            draft = dict(scope=scope, project=str(project), title="Synthetic failure recognition",
                         request_id="fixture-experience",
                         admission=dict(future_decision="Verify the dependent conditions before deciding whether a state can change.",
                                        evidence_ref="fixture:runtime"), experience=dict(
                             object_id_prefixes=["OBJ"],
                             cues=[dict(cue_id="cancellation",label="状态约束",evidence_refs=["fixture:runtime"],matches=[dict(op="token",normalize="whitespace",entrances=["取消 OBJ-001"])])],
                             pitfall="An isolated task assumes a local status represents every condition",
                             counterexample="Synthetic observation: 取消受状态约束与关联影响限制",
                             impact="An isolated state transition may miss a required condition",
                             applicability="Only the documented synthetic cancellation scenario",
                             boundary="Approval withdrawal and inspection alone are different tasks",
                             evidence=[dict(kind="runtime", reference="fixture:runtime",
                                            observation="Only a protocol fixture; not a real incident")]))
            if not rejects_cue_text(binary):
                draft["experience"]["cues"][0]["text"] = "合成取消实验中本地状态未覆盖关联影响限制。"
            obsolete = json.loads(json.dumps(draft))
            obsolete["experience"]["anchors"] = ["ObjectType"]
            host.tool("memory_experience_record", obsolete, expect_error=True)
            obsolete = json.loads(json.dumps(draft))
            cue = obsolete["experience"]["cues"][0]
            cue.pop("matches")
            cue["entrances"] = [{"kind": "business_signal", "value": "取消 OBJ-001"}]
            host.tool("memory_experience_record", obsolete, expect_error=True)
            missing = dict(draft)
            missing.pop("admission")
            assert_rejected_unchanged(missing, "admission")
            assert_rejected_unchanged(dict(draft, admission=None), "admission")
            blank = dict(draft, admission=dict(draft["admission"], future_decision="　 "))
            assert_rejected_unchanged(blank, "admission.future_decision")
            wrong_ref = dict(draft, admission=dict(draft["admission"], evidence_ref="fixture:runtime "))
            assert_rejected_unchanged(wrong_ref, "admission.evidence_ref")
            # Cue-text rejection depends on the target's write boundary; a
            # historical-tag binary legitimately accepts the retired field.
            if rejects_cue_text(binary):
                authored_text = json.loads(json.dumps(draft))
                authored_text["experience"]["cues"][0]["text"] = "合成取消实验中本地状态未覆盖关联影响限制。"
                assert_rejected_unchanged(authored_text, "experience.cues[0].text")
            saved = host.tool("memory_experience_record", draft)
            assert saved["indexed"]
            # The admission reason travels with the record for a later review, and only there:
            # memory_read shows it; no search reaches it.
            admission = host.tool("memory_read", {"id": saved["id"]})["entry"]["profile"]["admission"]
            assert admission["future_decision"] == draft["admission"]["future_decision"] and admission["evidence_ref"] == "fixture:runtime" and admission["admitted_at"], admission
            assert not host.tool("memory_search", dict(scope=scope, query="dependent conditions"))["results"]
            assert_rejected_unchanged(missing, "admission")
            preview = saved["trigger_preview"]
            # A new record waits for a review: its entrances are listed, and it does not interrupt.
            assert preview == {
                "scope": scope, "record_status": "pending", "wakeup_enabled": True, "entrance_count": 1,
                "entrances": [{"cue_id": "cancellation", "op": "token", "case_sensitive": False, "normalize": "whitespace", "value": "取消 OBJ-001"}],
            }, preview
            assert host.tool("memory_experience_record", draft)["id"] == saved["id"]
            reference = dict(scope=scope, project=str(project), title="Synthetic confirmed convention",
                             request_id="fixture-agreement", agreement=dict(
                                 object_id_prefixes=["OBJ"],
                                 cues=[dict(cue_id="confirm", label="确认要求",
                                            text="Synthetic agreement: obtain current evidence before preparing an attachment",
                                            evidence_refs=["fixture:owner-confirmed"],
                                            matches=[dict(op="token", normalize="whitespace", entrances=["取消 OBJ-001"])])],
                                 requirement="Synthetic agreement: obtain current evidence before preparing an attachment",
                                 applicability="Only the isolated example business scope",
                                 boundary="No database access permission and no approval withdrawal",
                                 authority="isolated fixture owner", confirmation_reference="fixture:owner-confirmed",
                                 evidence=[dict(kind="business", reference="fixture:owner-confirmed",
                                                path="agreement.txt", observation="Synthetic existing agreement")]))
            obsolete = json.loads(json.dumps(reference))
            obsolete["agreement"]["signals"] = ["取消"]
            host.tool("memory_reference_record", obsolete, expect_error=True)
            agreement = host.tool("memory_reference_record", reference)
            assert agreement["indexed"]
            assert agreement["trigger_preview"]["entrances"] == [
                {"cue_id": "confirm", "op": "token", "case_sensitive": False, "normalize": "whitespace", "value": "取消 OBJ-001"},
            ], agreement
            query = dict(scope=scope, project=str(project), task="Compare the current cancellation scenario",
                         questions="Which observed constraints challenge the current assumption?",
                         queries=[dict(terms=["状态约束"], match="all"),
                                  dict(terms=["关联影响"], match="all")])
            started = time.perf_counter()
            result = host.tool("memory_experience_lookup", query)
            elapsed = (time.perf_counter() - started) * 1000
            assert result["query_count"] == 2
            assert len(result["items"]) == 1 and result["items"][0]["id"] == saved["id"]
            assert result["items"][0]["matched_queries"] == [0, 1]
            assert len(json.dumps(result, ensure_ascii=False).encode()) <= 8192
            # Search and page the two source identities through the SAME tool.
            query.update(queries=[dict(terms=["取消"], match="all")], limit=1)
            page = host.tool("memory_experience_lookup", query)
            assert page["has_more"] and page["next_cursor"]
            first = page["items"][0]["id"]
            query["cursor"] = page["next_cursor"]
            second = host.tool("memory_experience_lookup", query)
            assert second["items"][0]["id"] != first and not second["has_more"]
            assert {first, second["items"][0]["id"]} == {saved["id"], agreement["id"]}
            bad = dict(query, queries=[dict(terms=["其他条件"])])
            host.tool("memory_experience_lookup", bad, expect_error=True)
            source.write_text("Changed synthetic agreement.", encoding="utf-8")
            query.pop("cursor")
            query["limit"] = 3
            drift = host.tool("memory_experience_lookup", query)
            ref = next(x for x in drift["items"] if x["id"] == agreement["id"])
            assert ref["source_kind"] == "agreement_reference" and ref["experience"] is None
            assert ref["locations"][0]["content_changed"]
            no_authority = json.loads(json.dumps(reference))
            no_authority["request_id"] = "unconfirmed"
            no_authority["agreement"]["authority"] = ""
            no_authority["agreement"]["cues"][0]["evidence_refs"] = ["missing-agreement-reference"]
            errors = host.tool("memory_reference_record", no_authority, expect_error=True)["content"][0]["text"]
            assert "agreement.authority" in errors and "agreement.cues[0].evidence_refs[0]" in errors, errors
            # Run the configured executable hook, not only the store methods.
            admit(saved["id"])
            events = json.loads(config.read_text())["hooks"]["events"]
            handler = events["PreToolUse"][0]["hooks"][0]
            def hook(name, **fields):
                payload = dict(hook_event_name=name, cwd=str(project), session_id="business-fixture",
                               turn_id="business-input", event_id="business-input", **fields)
                process = subprocess.run([handler["command"], *handler["args"]],
                                         input=json.dumps(payload, ensure_ascii=False),
                                         text=True, encoding="utf-8", capture_output=True, check=True)
                return json.loads(process.stdout) if process.stdout.strip() else {}
            assert hook("UserPromptSubmit", prompt="PRIVATE_PROMPT_SENTINEL") == {}
            assert hook("PostToolUse", tool_name="mcp__office__get_ticket",
                        tool_response={"content":[{"type":"text","text":"取消 OBJ-001 PRIVATE_RESULT_SENTINEL"}]}) == {}
            assert hook("PreToolUse", tool_name="mcp__mysql__query",
                        tool_input={"sql":"select status from t where object_no='OBJ-002'"}) == {}
            blocked = hook("PreToolUse", tool_name="mcp__mysql__query",
                           tool_input={"sql":"select status from t where object_no='OBJ-001'"})
            assert blocked["hookSpecificOutput"]["permissionDecision"] == "deny", blocked
            import re
            challenge = re.search(r'challenge_id="([a-f0-9]{32})"', blocked["reason"]).group(1)
            lookup_args = dict(scope=scope, task="Current synthetic cancellation investigation",
                questions="Compare source conditions against actual evidence",
                queries=[dict(terms=["状态约束"])], challenge_id=challenge)
            lookup_name="mcp__decision_memory__memory_experience_lookup"
            assert hook("PreToolUse",tool_name=lookup_name,tool_use_id="native-business-lookup",tool_input=lookup_args)=={}
            resolved = host.tool("memory_experience_lookup",lookup_args)
            assert resolved["challenge_outcome"] == "response_generated"
            assert {x["id"] for x in resolved["items"]} == {saved["id"], agreement["id"]}
            assert hook("PostToolUse",tool_name=lookup_name,tool_use_id="native-business-lookup",tool_response={"content":[{"type":"text","text":json.dumps(resolved)}]})=={}
            assert hook("PreToolUse", tool_name="mcp__mysql__query",
                        tool_input={"sql":"select status from t where object_no='OBJ-001'"}) == {}
            assert not host.tool("memory_search", dict(scope=scope, query="PRIVATE_PROMPT_SENTINEL PRIVATE_RESULT_SENTINEL",
                                                      include_events=True))["results"]
            revision = json.loads(json.dumps(draft))
            revision.update(previous_id=saved["id"], request_id="fixture-revision")
            body = revision["experience"]
            original_evidence = body["evidence"][:]
            body["counterexample"] = "例" * 241
            body["evidence"] += [
                dict(kind="runtime", reference="fixture:second", observation="A second fixture observation"),
                dict(kind="runtime", reference="fixture:third", observation="A third fixture observation"),
                dict(kind="business", reference="fixture:fourth", observation="述" * 181),
            ]
            body["cues"][0]["evidence_refs"] = ["misspelled-fixture-reference"]
            rejected = host.tool("memory_experience_record", revision, expect_error=True)["content"][0]["text"]
            assert "no write performed" in rejected, rejected
            for issue in (
                "experience.counterexample: needs 1-240 Unicode characters, got 241",
                "experience.evidence: needs 1-3 actual evidence locators, got 4",
                "experience.evidence[3].observation: needs 1-180 Unicode characters, got 181",
                "experience.cues[0].evidence_refs[0]: does not match any experience.evidence[].reference",
            ):
                assert issue in rejected, rejected
            assert "misspelled-fixture-reference" not in rejected, rejected
            assert host.tool("memory_read", {"id": saved["id"]})["entry"]["current"]

            body["counterexample"] = "An independent synthetic condition also affects cancellation."
            body["evidence"] = original_evidence
            body["cues"][0]["evidence_refs"] = ["fixture:fourth"]
            dangling = host.tool("memory_experience_record", revision, expect_error=True)["content"][0]["text"]
            assert "experience.cues[0].evidence_refs[0]" in dangling, dangling

            body["cues"][0]["evidence_refs"] = [original_evidence[0]["reference"]]
            typo = json.loads(json.dumps(revision))
            typo["experience"]["pitfall "] = typo["experience"].pop("pitfall")
            typo_error = host.tool("memory_experience_record", typo, expect_error=True)["content"][0]["text"]
            assert '"pitfall "' in typo_error, typo_error
            missing_revision = dict(revision)
            missing_revision.pop("admission")
            assert_rejected_unchanged(missing_revision, "admission")
            invalid_revision = dict(revision, admission=dict(revision["admission"], evidence_ref="removed-reference"))
            assert_rejected_unchanged(invalid_revision, "admission.evidence_ref")
            assert host.tool("memory_read", {"id": saved["id"]})["entry"]["current"]
            replacement = host.tool("memory_experience_record", revision)
            assert replacement["id"] != saved["id"] and replacement["root_id"] == saved["root_id"], replacement
            assert not host.tool("memory_read", {"id": saved["id"]})["entry"]["current"]
            assert host.tool("memory_read", {"id": replacement["id"]})["entry"]["previous_id"] == saved["id"]
            assert replacement["trigger_preview"] == preview, replacement

            alias_edit = json.loads(json.dumps(revision))
            alias_edit.update(previous_id=replacement["id"], request_id="fixture-entrances")
            entrances = [f"取消 OBJ-00{i}" for i in range(2, 7)]
            alias_edit["experience"]["cues"][0]["matches"][0]["entrances"] = entrances
            refreshed = host.tool("memory_experience_record", alias_edit)
            assert refreshed["reused"] and refreshed["id"] == replacement["id"], refreshed
            refreshed_preview = refreshed["trigger_preview"]
            assert refreshed_preview["entrance_count"] == 5, refreshed_preview
            assert [item["value"] for item in refreshed_preview["entrances"]] == entrances[:4], refreshed_preview
            actual = host.tool("memory_read", {"id": refreshed["id"]})["entry"]["profile"]["experience"]["cues"][0]["matches"][0]["entrances"]
            assert actual == entrances, actual

            superseded = host.tool("memory_experience_record", draft)
            assert superseded["id"] == saved["id"] and superseded["trigger_preview"]["record_status"] == "superseded", superseded
            assert not superseded["trigger_preview"].get("entrances"), superseded
            subprocess.run(setup + ["--disable-wakeup"], check=True, capture_output=True)
            disabled = host.tool("memory_experience_record", alias_edit)["trigger_preview"]
            # New entrances were not reviewed with the record, so it waits again.
            assert disabled["record_status"] == "pending" and disabled["wakeup_enabled"] is False, disabled
        finally:
            host.close()
        print(json.dumps(dict(result="PASS", coverage="actual executable MCP: indexed writes, trigger previews, revisions, multi-query recall, source identity, paging, drift and admission",
                              model_quality_verified=False, query_ms=round(elapsed, 2),
                              original_library_touched=False), ensure_ascii=False))


if __name__ == "__main__":
    main()
