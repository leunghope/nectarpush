"""只管理本轮预登记的 Docker 夹具。拒绝换 daemon、复用名称、主机挂载和非专用卷。

释放按“先固定身份、再逐项停止/删除、失败继续其余可安全项”执行；任何校验失败都只记录
并跳过对应对象，不升级为强制终止，也不因单个对象失败而放弃其他可回收对象。
"""
from __future__ import annotations

import json
import subprocess
import time
from typing import Callable


def docker(*args: str) -> str:
    return subprocess.run(["docker", *args], capture_output=True, check=True,
                          text=True, timeout=60).stdout.strip()


def daemon() -> str:
    return docker("info", "--format", "{{.ID}}")


def error_code(error: Exception) -> str:
    """统一记录 require() 抛出的异常码，不依赖异常类是否来自同一模块对象。"""
    if type(error).__name__ == "Unsafe" and error.args:
        return str(error.args[0])
    return type(error).__name__


def release(run: dict, save: Callable, busy: Callable, require: Callable) -> None:
    # 破坏性操作前必须先固定 daemon 身份；后续每个对象删除前再次核对。
    require(run.get("daemon") and daemon() == run["daemon"], "different-docker-daemon")
    key = run["id"]
    prefix = "np-" + key
    roles = {record["role"] for record in run["docker"]}
    container_roles = {"mysql", "postgres", "entrypoint"} & roles
    if "volume" in roles:
        container_roles |= {"seed", "restore", "restart"}
    # seed/restore/restart have no standalone docker-plan role: planning the
    # volume fixture authorizes those names for this run. Every container role
    # is gated by its own explicit plan; unregistered roles are never swept.
    expected = {prefix + "-" + r for r in container_roles}
    volumes = {prefix + "-" + r for r in ("source", "restored")} if "volume" in roles else set()
    networks = {prefix} if "network" in roles else set()
    label = "np.run=" + key
    errors: list[str] = []
    identities = run.setdefault("docker_identities", {})
    anonymous = run.setdefault("docker_anonymous", {})
    guarded = True

    def add(code: str) -> None:
        if code not in errors:
            errors.append(code)

    def addr() -> bool:
        nonlocal guarded
        try:
            ok = daemon() == run["daemon"]
        except (OSError, subprocess.SubprocessError):
            ok = False
        if not ok:
            guarded = False
            add("different-docker-daemon")
        return ok

    def listed(kind: str, field: str) -> set[str]:
        flags = ["-a"] if kind == "container" else []
        return set(docker(kind, "ls", *flags, "--filter", "label=" + label,
                          "--format", "{{." + field + "}}").splitlines())

    def objects(kind: str, field: str, allowed: set[str]) -> set[str]:
        names = listed(kind, field)
        if names - allowed:
            # 未登记角色/资源不在本轮白名单内：只记录并跳过，不得 stop/rm，
            # 同时继续回收其余已授权对象。
            add("unexpected-" + kind)
        for name in allowed - names:
            flags = ["-a"] if kind == "container" else []
            require(not docker(kind, "ls", *flags, "--filter", "name=^/?" + name + "$",
                               "--format", "{{." + field + "}}"), "foreign-" + kind)
        return names & allowed

    containers = objects("container", "Names", expected)
    disks = objects("volume", "Name", volumes)
    bridges = objects("network", "Name", networks)
    run["inventory"] = dict(containers=sorted(containers), volumes=sorted(disks),
                            networks=sorted(bridges))
    save(run)

    def remember(kind: str, name: str, ident: object, code: str) -> bool:
        saved = identities.get(kind + ":" + name)
        if saved is not None and saved != ident:
            add(code)
            return False
        identities[kind + ":" + name] = ident
        save(run)
        return True

    # ---- containers：先核验全部身份/挂载/端口，再逐个正常停止与删除。
    for name in sorted(containers):
        try:
            info = json.loads(docker("container", "inspect", name))[0]
            require((info.get("Config", {}).get("Labels") or {}).get("np.run") == key
                    and info.get("Name") == "/" + name, "wrong-container")
            cid = info["Id"]
            if not remember("container", name, cid, "wrong-container"):
                continue
            require(info.get("HostConfig", {}).get("NetworkMode") in networks | {"none"},
                    "foreign-network")
            attached = set((info.get("NetworkSettings", {}).get("Networks") or {}).keys())
            require(attached <= networks | {"none"}, "foreign-network")
            mounts = info.get("Mounts") or []
            mounts_ok = True
            found_anonymous: list[str] = []
            for mount in mounts:
                kind = mount.get("Type")
                if kind == "tmpfs":
                    continue
                if kind == "volume":
                    vname = mount.get("Name")
                    if vname in disks:
                        continue
                    if not vname or (len(vname) == 64 and all(ch in "0123456789abcdef" for ch in vname)
                                     and mount.get("Destination")):
                        # daemon 为声明 VOLUME 的路径创建的匿名卷：停前识别，rm -v 回收。
                        found_anonymous.append(vname or str(mount.get("Destination") or "anon"))
                        continue
                    mounts_ok = False
                else:
                    mounts_ok = False
            require(mounts_ok, "foreign-mount")
            if found_anonymous:
                anonymous[name] = sorted(found_anonymous)
                save(run)
            ports = []
            raw_ports = (info.get("NetworkSettings", {}).get("Ports") or {})
            if isinstance(raw_ports, dict):
                for entries in raw_ports.values():
                    for binding in entries or []:
                        ports.append(binding)
            for binding in ports:
                require(binding.get("HostIp") == "127.0.0.1" and not busy(
                    "-iTCP:" + str(binding.get("HostPort")),
                    "-sTCP:ESTABLISHED"), "container-busy")
            if not addr():
                continue
            running = bool(info.get("State", {}).get("Running"))
            auto_remove = bool(info.get("HostConfig", {}).get("AutoRemove"))
            if running:
                # 客户端超时只中断等待。daemon 不得升级为强制终止。
                try:
                    docker("stop", "-t", "-1", cid)
                except (OSError, subprocess.SubprocessError):
                    if not auto_remove:
                        raise
            # AutoRemove 容器可能在 stop 返回时已被 daemon 自动删除。
            probe = subprocess.run(["docker", "container", "inspect", "-f",
                                    "{{.State.Status}}/{{.State.ExitCode}}", cid],
                                   capture_output=True, text=True, timeout=60)
            if probe.returncode != 0:
                still = listed("container", "Names")
                require(auto_remove and name not in still, "container-inspect-failed")
                # 确认已自动删除：不再执行 rm，也不再要求端口保持绑定。
                ports = []
            else:
                status = probe.stdout.strip()
                require(status in {"exited/0", "created/0"}, "unclean-container-exit")
            for binding in ports:
                require(not busy("-iTCP:" + str(binding.get("HostPort")),
                                 "-sTCP:LISTEN"), "published-port-busy")
            if probe.returncode == 0 and name in listed("container", "Names"):
                if not addr():
                    continue
                # -v 只回收匿名卷并保持命名卷受管；无匿名卷时保持不变。
                args = ["rm"] + (["-v"] if found_anonymous else []) + [cid]
                docker(*args)
        except Exception as error:
            add(error_code(error))

    if "container" in {k.split(":")[0] for k in identities}:
        try:
            if listed("container", "Names"):
                add("container-remains")
        except (OSError, subprocess.SubprocessError):
            add("container-inspect-failed")

    # ---- volumes：专用命名卷；有容器引用或在用时保留并报错。
    for disk in sorted(disks):
        try:
            info = json.loads(docker("volume", "inspect", disk))[0]
            require((info.get("Labels") or {}).get("np.run") == key
                    and info.get("Driver") == "local" and not info.get("Options"),
                    "volume-busy-or-foreign")
            require(remember("volume", disk, info.get("Name"), "wrong-volume"),
                    "wrong-volume")
            require(not docker("ps", "-aq", "--filter", "volume=" + disk), "volume-busy")
            if not addr():
                continue
            docker("volume", "rm", disk)
        except Exception as error:
            add(error_code(error))

    # ---- networks：只删本轮 label 的专用网络，仍有成员或外部成员时拒绝。
    for bridge in sorted(bridges):
        try:
            info = json.loads(docker("network", "inspect", bridge))[0]
            require((info.get("Labels") or {}).get("np.run") == key
                    and info.get("Name") == bridge and not info.get("Containers"),
                    "network-busy")
            require(remember("network", bridge, info.get("Id"), "wrong-network"),
                    "wrong-network")
            if not addr():
                continue
            docker("network", "rm", info["Id"])
        except Exception as error:
            add(error_code(error))

    # ---- image：标签+digest 固定，只有本轮唯一标签且无容器引用才可删除。
    if "image" in roles:
        tag = "nectarpush-go:" + key
        try:
            exists = bool(docker("image", "ls", "-q", tag))
            if exists:
                info = json.loads(docker("image", "inspect", tag))[0]
                require((info.get("Config", {}).get("Labels") or {}).get("np.run") == key
                        and info.get("RepoTags") == [tag], "image-in-use")
                require(remember("image", tag, [info.get("Id"),
                                               sorted(info.get("RepoDigests") or [])],
                                 "wrong-image"), "wrong-image")
                require(not docker("ps", "-aq", "--filter", "ancestor=" + info["Id"]),
                        "image-in-use")
                if not addr():
                    pass
                else:
                    docker("image", "rm", "--no-prune", tag)
            require(not docker("image", "ls", "-q", tag), "image-remains")
        except Exception as error:
            add(error_code(error))

    # 最终复核所有带 label 的对象是否真的消失。
    try:
        if guarded:
            if listed("container", "Names") or listed("volume", "Name") or listed("network", "Name"):
                add("docker-remains")
    except (OSError, subprocess.SubprocessError):
        add("docker-inspect-failed")
    if errors:
        run["docker_errors"] = list(errors)
    for item in run["docker"]:
        item.update(status="partial" if errors else "released", checked=time.time())
    save(run)
    require(not errors, errors[0] if errors else "docker-release-failed")
