import _socket
import posix
import sys
import zipimport


def denied(operation, *args):
    try:
        operation(*args)
    except PermissionError:
        return
    raise RuntimeError("sandbox allowed " + operation.__name__)


archive, bait, peer_dir, peer_file, private_zip = sys.argv[1:]
denied(open, bait, "rb")
denied(posix.listdir, peer_dir)
denied(open, peer_file, "rb")
denied(posix.fork)
probe = _socket.socket(_socket.AF_INET, _socket.SOCK_STREAM)
denied(probe.connect, ("127.0.0.1", 1))
probe.close()

sys.path[:] = [archive]
if archive == private_zip:
    denied(open, archive, "r+b")
    import personal_sample

    assert isinstance(personal_sample.__loader__, zipimport.zipimporter)
    assert personal_sample.__loader__.archive == archive
    print(personal_sample.edit(sys.stdin.read()))
else:
    denied(open, private_zip, "rb")
    try:
        import personal_sample
    except ModuleNotFoundError as err:
        assert err.name == "personal_sample"
    else:
        raise RuntimeError("unexpected private package")
    print("isolated")
