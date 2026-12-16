"""Check exported Python names, signatures and documented imports against Git."""

import argparse
import ast
import json
import re
import sys
from collections.abc import Iterable
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def literal_exports(module, name):
    for node in module.body:
        if (
            isinstance(node, ast.Assign)
            and isinstance(node.value, (ast.List, ast.Tuple))
            and any(
                isinstance(target, ast.Name) and target.id == "__all__" for target in node.targets
            )
        ):
            names = {item.value for item in node.value.elts if isinstance(item, ast.Constant)}
            if (
                not names
                or len(names) != len(node.value.elts)
                or not all(isinstance(n, str) for n in names)
            ):
                raise ValueError(f"{name} needs unique, literal public names")
            return names
    raise ValueError(f"{name} does not declare a literal __all__")


def function_signature(node):
    args = node.args
    parameters = [*args.posonlyargs, *args.args]
    defaults = [None] * (len(parameters) - len(args.defaults)) + args.defaults

    def describe(arg, default):
        annotation = ast.unparse(arg.annotation) if arg.annotation else ""
        if arg.arg in ("cls", "self"):
            annotation = ""
        return (
            arg.arg,
            annotation,
            ast.unparse(default) if default is not None else None,
        )

    return {
        "positional": [describe(arg, default) for arg, default in zip(parameters, defaults)],
        "positional_only": len(args.posonlyargs),
        "keyword": {
            arg.arg: describe(arg, default)
            for arg, default in zip(args.kwonlyargs, args.kw_defaults)
        },
        "vararg": ast.unparse(args.vararg) if args.vararg else None,
        "kwarg": ast.unparse(args.kwarg) if args.kwarg else None,
        "async": isinstance(node, ast.AsyncFunctionDef),
        "binding": [
            ast.unparse(item)
            for item in node.decorator_list
            if ast.unparse(item) in {"classmethod", "staticmethod", "property"}
        ],
        "returns": ast.unparse(node.returns) if node.returns else "",
    }


def preserves_signature(before, after, owner=""):
    if any(
        before[key] != after[key]
        for key in ("positional_only", "vararg", "kwarg", "async", "binding")
    ):
        return False
    if before["returns"] != after["returns"] and not (
        before["returns"] == "_M" and after["returns"] == owner
    ):
        return False
    count = len(before["positional"])
    if before["positional"] != after["positional"][:count]:
        return False
    if any(after["keyword"].get(k) != v for k, v in before["keyword"].items()):
        return False
    added = after["positional"][count:] + [
        v for k, v in after["keyword"].items() if k not in before["keyword"]
    ]
    return all(param[2] is not None for param in added)


def dataclass_options(node, name, aliases):
    target = node.func if isinstance(node, ast.Call) else node
    root, dot, attr = ast.unparse(target).partition(".")
    if aliases.get(root, root) + dot + attr != f"dataclasses.{name}":
        return None
    return {item.arg: item.value for item in getattr(node, "keywords", ())}


def dataclass_init(node, fields, module):
    aliases = {}
    constants = {}
    for statement in module.body:
        if statement is node:
            break
        if isinstance(statement, ast.ImportFrom) and statement.module == "dataclasses":
            for item in statement.names:
                aliases[item.asname or item.name] = f"dataclasses.{item.name}"
        elif isinstance(statement, ast.Import):
            for item in statement.names:
                if item.name == "dataclasses":
                    aliases[item.asname or item.name] = item.name
        elif isinstance(statement, (ast.Assign, ast.AnnAssign)):
            targets = statement.targets if isinstance(statement, ast.Assign) else [statement.target]
            for target in targets:
                if isinstance(target, ast.Name):
                    constants[target.id] = statement.value

    def option(options, key, default):
        if key not in options:
            return default
        value = options[key]
        if isinstance(value, ast.Name):
            value = constants.get(value.id)
        if isinstance(value, ast.Constant) and isinstance(value.value, bool):
            return value.value
        raise ValueError(f"cannot resolve {node.name} dataclass {key}={ast.unparse(options[key])}")

    for decorator in node.decorator_list:
        options = dataclass_options(decorator, "dataclass", aliases)
        if options is not None:
            break
    else:
        return None

    kw_only = option(options, "kw_only", False)
    for member in node.body:
        if not isinstance(member, ast.AnnAssign) or not isinstance(member.target, ast.Name):
            continue
        name = member.target.id
        annotation = ast.unparse(member.annotation)
        if annotation in {"KW_ONLY", "dataclasses.KW_ONLY"}:
            kw_only = True
            continue
        value = member.value
        args = dataclass_options(value, "field", aliases) if isinstance(value, ast.Call) else None
        if args is None:
            args = {}
        else:
            value = args.get("default")
        if annotation.split("[", 1)[0] in {"ClassVar", "typing.ClassVar"} or not option(
            args, "init", True
        ):
            fields[name] = None
            continue
        default = ast.unparse(value) if value is not None else None
        if "default_factory" in args:
            default = ("default_factory", ast.unparse(args["default_factory"]))
        fields[name] = (option(args, "kw_only", kw_only), (name, annotation, default))

    if not option(options, "init", True):
        return None
    positional = [("self", "", None)]
    keyword = {}
    for name, field in fields.items():
        if field is None:
            continue
        keyword_only, parameter = field
        if keyword_only:
            keyword[name] = parameter
        else:
            positional.append(parameter)
    return {
        "positional": positional,
        "positional_only": 0,
        "keyword": keyword,
        "vararg": None,
        "kwarg": None,
        "async": False,
        "binding": [],
        "returns": "None",
    }


def class_surface(module_name, node, modules, visited):
    members = {}
    methods = {}
    fields = {}
    bases = tuple(ast.unparse(base) for base in node.bases)
    for base in bases:
        inherited = resolve_binding(module_name, base, modules, visited)
        if inherited and inherited.get("kind") == "class":
            members.update(inherited["members"])
            methods.update(inherited["methods"])
            fields = {**inherited["fields"], **fields}
    local_methods = {}
    for member in node.body:
        if isinstance(member, (ast.FunctionDef, ast.AsyncFunctionDef)):
            if not member.name.startswith("_") or member.name in {
                "__init__",
                "__call__",
            }:
                local_methods.setdefault(member.name, []).append(function_signature(member))
        elif isinstance(member, ast.AnnAssign) and isinstance(member.target, ast.Name):
            name = member.target.id
            if not name.startswith("_"):
                members[name] = ast.unparse(member)
        elif isinstance(member, ast.Assign):
            for target in member.targets:
                if isinstance(target, ast.Name) and not target.id.startswith("_"):
                    members[target.id] = ast.unparse(member)
    constructor = dataclass_init(node, fields, modules[module_name])
    if constructor is not None and "__init__" not in local_methods:
        methods["__init__"] = [constructor]
    methods.update(local_methods)
    return {
        "kind": "class",
        "bases": bases,
        "members": members,
        "methods": methods,
        "fields": fields,
    }


def module_key(path: str) -> str:
    relative = Path(path).with_suffix("").as_posix().split("/src/", 1)[-1]
    relative = relative.removesuffix("/__init__")
    return relative.replace("/", ".")


def import_module(current_module: str, node: ast.ImportFrom) -> str:
    if node.level == 0:
        return node.module or ""
    package_parts = current_module.split(".")
    if not current_module.endswith(".__init__") and current_module.rpartition(".")[0]:
        package_parts = current_module.rpartition(".")[0].split(".")
    keep = max(0, len(package_parts) - node.level + 1)
    prefix = package_parts[:keep]
    if node.module:
        prefix.extend(node.module.split("."))
    return ".".join(prefix)


def resolve_binding(module_name: str, name: str, modules, visited=None):
    visited = set() if visited is None else visited
    key = (module_name, name)
    if key in visited or module_name not in modules:
        return None
    visited.add(key)
    module = modules[module_name]
    imported = {}
    for node in module.body:
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)) and node.name == name:
            return {"kind": "function", "signature": function_signature(node)}
        if isinstance(node, ast.ClassDef) and node.name == name:
            return class_surface(module_name, node, modules, visited)
        if (
            isinstance(node, ast.AnnAssign)
            and isinstance(node.target, ast.Name)
            and node.target.id == name
        ):
            return {"kind": "value", "value": ast.unparse(node)}
        if isinstance(node, ast.Assign) and any(
            isinstance(target, ast.Name) and target.id == name for target in node.targets
        ):
            return {"kind": "value", "value": ast.unparse(node)}
        if isinstance(node, ast.ImportFrom):
            target_module = import_module(module_name, node)
            for alias in node.names:
                imported[alias.asname or alias.name] = (target_module, alias.name)
    if name in imported:
        target_module, target_name = imported[name]
        return resolve_binding(target_module, target_name, modules, visited)
    return None


def exported_surface(sources: dict[str, str], filename: str):
    modules = {
        module_key(path): ast.parse(source, filename=path) for path, source in sources.items()
    }
    module_name = module_key(filename)
    if module_name not in modules:
        raise ValueError(f"Missing Python module {module_name} in {filename}")
    module = modules[module_name]
    exports = literal_exports(module, filename)
    surface = {
        name: resolve_binding(module_name, name, modules) or {"kind": "unresolved"}
        for name in exports
    }
    if module_name == "execlet.e2b":
        for attr, cls in (("Sandbox.commands", "_Commands"), ("Sandbox.files", "_Files")):
            service = resolve_binding(module_name, cls, modules)
            if service:
                surface[attr] = service
    return exports, surface


def documented_imports(paths: Iterable[Path], examples):
    imports: dict[str, set[str]] = {"execlet": set(), "execlet.e2b": set()}
    for i, path in enumerate(paths):
        snippets = re.findall(
            r"```(?:python|py)\s*\n(.*?)```", path.read_text(encoding="utf-8"), re.S
        )
        if not snippets:
            raise ValueError(f"Missing Python examples in {path}")
        if examples:
            (examples / f"example{i}.py").write_text("\n\n".join(snippets), encoding="utf-8")
        for snippet in snippets:
            tree = ast.parse(snippet, filename=str(path))
            for node in ast.walk(tree):
                if not isinstance(node, ast.ImportFrom) or node.module not in imports:
                    continue
                imports[node.module].update(alias.name for alias in node.names if alias.name != "*")
    return imports


def compatibility_errors(old_exports, old_surface, new_exports, new_surface, module):
    errors = []
    for name in sorted(old_exports - new_exports):
        errors.append(f"{module} removed reference export {name}")
    for name in sorted(old_surface.keys() - new_surface.keys() - old_exports):
        errors.append(f"{module} removed public service {name}")
    for export in sorted(old_surface.keys() & new_surface.keys()):
        before, after = old_surface[export], new_surface[export]
        if before == after:
            continue
        if before.get("kind") != after.get("kind"):
            errors.append(f"{module}.{export} changed public kind")
        elif before.get("kind") == "function":
            if not preserves_signature(before["signature"], after["signature"]):
                errors.append(f"{module}.{export} changed signature")
        elif before.get("kind") == "class":
            if before["bases"] != after["bases"]:
                errors.append(f"{module}.{export} changed base classes")
            for member, signature in before["members"].items():
                if after["members"].get(member) != signature:
                    errors.append(f"{module}.{export} changed or removed field {member}")
            for method, signature in before["methods"].items():
                current = after["methods"].get(method, [])
                if any(
                    not any(preserves_signature(old, new, export) for new in current)
                    for old in signature
                ):
                    errors.append(f"{module}.{export}.{method} changed or removed signature")
        elif before.get("kind") == "value" and before != after:
            errors.append(f"{module}.{export} changed its exported value or alias")
    return errors


def sources(root):
    src = root / "sandbox-python/src"
    package = src / "execlet"
    if not package.is_dir() and root != ROOT:
        package = src / "tiny_sandbox"
    return {
        "sandbox-python/src/execlet/" + path.name: path.read_text(encoding="utf-8")
        for path in package.glob("*.py")
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, default=ROOT)
    parser.add_argument("--examples", type=Path)
    args = parser.parse_args()
    current = sources(args.candidate)
    baseline = sources(args.baseline)
    if args.examples:
        config = {
            "extraPaths": [str(args.candidate.resolve() / "sandbox-python/src")],
            "pythonVersion": "3.10",
            "typeCheckingMode": "basic",
            "include": ["*.py"],
        }
        (args.examples / "pyrightconfig.json").write_text(json.dumps(config))
    docs = documented_imports(
        [
            ROOT / "sandbox-python/README.md",
            ROOT / "docs/sdk-python.md",
            ROOT / "examples/e2b/README.md",
        ],
        args.examples,
    )
    failures = []
    for module, filename in [("execlet", "__init__.py"), ("execlet.e2b", "e2b.py")]:
        path = "sandbox-python/src/execlet/" + filename
        try:
            before = exported_surface(baseline, path)
            after = exported_surface(current, path)
        except ValueError as exc:
            failures.append(f"{module}: {exc}")
            continue
        failures.extend(compatibility_errors(*before, *after, module))
        for name, binding in after[1].items():
            if binding["kind"] == "unresolved":
                failures.append(f"cannot resolve {module}.{name}")
        missing = sorted(docs[module] - after[0])
        if missing:
            failures.append(f"documented {module} imports are not exported: {', '.join(missing)}")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print("Python exports, signatures and documented imports are compatible")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
