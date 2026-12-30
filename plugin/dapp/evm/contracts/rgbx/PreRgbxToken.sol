//DO NOT EDIT.
pragma solidity 0.8.39;

library PreRgbxToken {
    /*
     * 跨链资产映射预编译地址（rgbx 预编译），PRECOMPILE 不可修改。
     * 预编译只接受按官方模板创建并完成注册的包装合约调用，from 由包装合约填入 msg.sender。
     */
    address constant private PRECOMPILE = address(0x0000000000000000000000000000000000200003);

    function register(string memory symbol) internal {
        (bool success, bytes memory returnData) = PRECOMPILE.call(
            abi.encodeWithSignature("register(string)", symbol)
        );
        if (!success) {
            assembly {
                revert(add(returnData, 0x20), mload(returnData))
            }
        }
        // 分叉未生效时预编译返回空成功；注册必须真正写入登记，不能静默跳过。
        require(returnData.length == 32, "RgbxToken: precompile unavailable");
        require(abi.decode(returnData, (bool)), "RgbxToken: registration rejected");
    }

    function decimals() internal view returns (uint8) {
        (bool success, bytes memory returnData) = PRECOMPILE.staticcall(
            abi.encodeWithSignature("decimals()")
        );
        if (!success) {
            assembly {
                revert(add(returnData, 0x20), mload(returnData))
            }
        }
        require(returnData.length == 32, "RgbxToken: precompile unavailable");
        return abi.decode(returnData, (uint8));
    }

    function totalSupply() internal view returns (uint256) {
        (bool success, bytes memory returnData) = PRECOMPILE.staticcall(
            abi.encodeWithSignature("totalSupply()")
        );
        if (!success) {
            assembly {
                revert(add(returnData, 0x20), mload(returnData))
            }
        }
        require(returnData.length == 32, "RgbxToken: precompile unavailable");
        return abi.decode(returnData, (uint256));
    }

    function balanceOf(address account) internal view returns (uint256) {
        (bool success, bytes memory returnData) = PRECOMPILE.staticcall(
            abi.encodeWithSignature("balanceOf(address)", account)
        );
        if (!success) {
            assembly {
                revert(add(returnData, 0x20), mload(returnData))
            }
        }
        require(returnData.length == 32, "RgbxToken: precompile unavailable");
        return abi.decode(returnData, (uint256));
    }

    function transfer(address sender, address recipient, uint256 amount) internal {
        (bool success, bytes memory returnData) = PRECOMPILE.call(
            abi.encodeWithSignature("transfer(address,address,uint256)", sender, recipient, amount)
        );
        if (!success) {
            assembly {
                revert(add(returnData, 0x20), mload(returnData))
            }
        }
        require(returnData.length == 32 && abi.decode(returnData, (bool)), "RgbxToken: transfer rejected");
    }
}
